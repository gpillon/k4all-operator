package controller

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

const (
	vipCP     = "vip-cp1"
	vipCP2    = "vip-cp2"
	vipWorker = "vip-w1"
	labVIP    = "192.0.2.234"
)

func haOf(kind, iface string) k4allv1alpha1.HAConfig {
	return k4allv1alpha1.HAConfig{Type: kind, Interface: iface, ApiControlEndpoint: labVIP}
}

func mainBridge() k4allv1alpha1.NetworkBridge {
	return testBridge(labBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
}

// A bridge takes the address of a control plane only where the host moves
// the API VIP: kube-vip with the automatic interface.
func TestPlan_APIVIPRefusesWhatItCannotFollow(t *testing.T) {
	tests := []struct {
		name   string
		ha     k4allv1alpha1.HAConfig
		bridge k4allv1alpha1.NetworkBridge
		refuse string
		move   *vipMove
	}{
		{name: "no HA", ha: k4allv1alpha1.HAConfig{Type: "none"}, bridge: mainBridge()},
		{name: "kube-vip, automatic", ha: haOf(haKubeVIP, "auto"), bridge: mainBridge(), move: &vipMove{From: labNIC, To: labBridge, Follow: true}},
		{name: "kube-vip, interface not said", ha: haOf(haKubeVIP, ""), bridge: mainBridge(), move: &vipMove{From: labNIC, To: labBridge, Follow: true}},
		{name: "the main NIC by its name", ha: haOf(haKubeVIP, ""), bridge: testBridge(labBridge, nics(labNIC)), move: &vipMove{From: labNIC, To: labBridge, Follow: true}},
		{name: "kube-vip set by hand", ha: haOf(haKubeVIP, labNIC), bridge: mainBridge(), refuse: "ha.interface of the ClusterConfig keeps the API VIP on ens18"},
		{name: "keepalived", ha: haOf(haKeepalived, "auto"), bridge: mainBridge(), refuse: "keepalived is not supported from v0.8.0"},
		{name: "the VIP's own NIC, without the main address", ha: haOf(haKubeVIP, "ens19"), bridge: testBridge(labBridge, nics("ens19")),
			refuse: "ens19 announces the API VIP"},
		{name: "a VIP that is no address", ha: k4allv1alpha1.HAConfig{Type: haKubeVIP, ApiControlEndpoint: "x;reboot"}, bridge: mainBridge(),
			refuse: "is not an address"},
		{name: "keepalived, another NIC", ha: haOf(haKeepalived, "auto"), bridge: testBridge(labBridge, nics("ens19"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := planOf([]k4allv1alpha1.NetworkBridge{tt.bridge}, nil,
				planNode{name: "n1", kind: nodeTypeControl, state: plainNode(), vip: apiVIPOf(tt.ha)})
			on := p.bridges[labBridge]
			if tt.refuse != "" {
				if on.phase != k4allv1alpha1.NetworkPhaseFailed || on.reason != k4allv1alpha1.NetworkReasonVIPRefused ||
					!strings.Contains(on.message, tt.refuse) || p.desired != nil {
					t.Fatalf("not refused: %+v, %v", on, p.desired)
				}
				return
			}
			if on.phase != "" {
				t.Fatalf("refused: %+v", on)
			}
			if p.vip != nil {
				p.vip.Key = ""
			}
			if !reflect.DeepEqual(p.vip, tt.move) {
				t.Errorf("move %+v, want %+v", p.vip, tt.move)
			}
		})
	}
}

// A bridge that has the address already is not refused, and gives it back
// with the VIP: to a NIC, or by a check that it is announced there.
func TestPlan_APIVIPOfABridgeThatGoes(t *testing.T) {
	first := planOne(t, []k4allv1alpha1.NetworkBridge{mainBridge()}, nil, plainNode())
	node := planNode{name: "n1", kind: nodeTypeControl, state: carryingNode(), made: first.made, applied: first.intent}
	for kind, follow := range map[string]bool{haKubeVIP: true, haKeepalived: false} {
		node.vip = apiVIPOf(haOf(kind, ""))
		stays := planOf([]k4allv1alpha1.NetworkBridge{mainBridge()}, nil, node)
		if on := stays.bridges[labBridge]; on.phase != "" || stays.vip != nil {
			t.Errorf("%s: the bridge that has the address: %+v, move %+v", kind, on, stays.vip)
		}
		goes := planOf(nil, nil, node)
		if goes.vip == nil || goes.vip.From != labBridge || goes.vip.To != labNIC || goes.vip.Follow != follow {
			t.Errorf("%s: the move back: %+v", kind, goes.vip)
		}
	}
}

// The control plane that holds the VIP has it on its NIC, next to its own
// address: a bridge must not take it as one of the node's.
func TestNetworkState_WithoutAnnouncedAddresses(t *testing.T) {
	address := func(ip string, prefix int64) interface{} {
		return map[string]interface{}{"ip": ip, "prefix-length": prefix}
	}
	state := plainNode(ethernet("ens21", map[string]interface{}{"enabled": true, "dhcp": false,
		"address": []interface{}{address(labVIP, 32)}}, off))
	main := state.uplinkIface(labNIC)
	main["ipv4"].(map[string]interface{})["address"] = []interface{}{address("192.0.2.10", 24), address(labVIP, 32)}
	state.current["interfaces"].([]interface{})[0] = main
	state.withoutAnnounced(apiVIPOf(haOf(haKubeVIP, "auto")))
	if got := addresses(state.uplinkIface(labNIC)); !reflect.DeepEqual(got, []string{"192.0.2.10/24"}) {
		t.Errorf("the NIC's addresses: %v", got)
	}
	if got := addresses(state.uplinkIface("ens21")); len(got) != 1 {
		t.Errorf("the only address of an interface went: %v", got)
	}
}

// vipHost is a node for the script: its files, and stubs of its tools.
type vipHost struct {
	t   *testing.T
	dir string
	// gives: the script gives the VIP away first.
	gives bool
}

func newVIPHost(t *testing.T, route, held string) *vipHost {
	t.Helper()
	h := &vipHost{t: t, dir: t.TempDir()}
	h.file("route", route)
	h.file("manifest", "vip_interface="+held+"\n")
	// A control plane that joined: its own file knows of no HA.
	h.file("config", "spec:\n  cluster:\n    ha:\n      type: none\n")
	h.file("admin.conf", "the cluster's\n")
	if err := os.Mkdir(filepath.Join(h.dir, "scratch"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The VIP leaves the node when kube-vip's manifest is away and another
	// node takes it, and does not come back with the manifest.
	h.tool("ip", `case "$*" in
*addr*)
	[ -e D/manifest ] || { : >D/was-away; [ ! -e D/others ] || : >D/given; }
	[ -e D/given ] || echo "2: ens18 inet `+labVIP+`/32"
	;;
*) echo "default via 192.0.2.1 dev $(cat D/route) proto dhcp metric 100" ;;
esac`)
	h.tool("systemctl", `[ "$*" = "-q is-active k4all-upgrade-agent.timer" ] && [ ! -e D/no-agent ]`)
	// vip_interface of a manifest on stdin.
	h.tool("yq", `sed -n 's/^vip_interface=//p'`)
	// An API server that is not ready answers all the same: only -f tells.
	h.tool("curl", `case "$1" in *f*) [ ! -e D/sick ] || exit 22 ;; esac
[ ! -e D/dead ]`)
	h.tool("sleep", `exec /bin/sleep 0.02`)
	// The tool of v2.7.6: ha.* of the ClusterConfig, of the node's own file
	// when the API does not answer.
	h.tool("k4all-upgrade", `# KUBE_VIP_ASIDE = "D/aside"
[ "$1" = kube-vip-manifest ] || exit 9
[ ! -s D/broken ] || { cat D/broken >&2; exit 2; }
if [ -e D/api-down ] || ! grep -q "the cluster's" D/admin.conf; then
	grep -q 'type: kubevip' D/config && grep -q 'interface: auto' D/config && grep -q '"`+labVIP+`"' D/config || { echo "nothing to write" >&2; exit 0; }
fi
[ "${2:-}" = --write ] || { echo "vip_interface=$(cat D/route)"; exit 0; }
echo written >>D/writes
echo "vip_interface=$(cat D/route)" >D/manifest`)
	h.fakeMounts()
	return h
}

// fakeMounts stands for unshare and mount, which need root: a bind mount is a
// copy, undone at the end of the "namespace". withRealMounts has the real
// ones.
func (h *vipHost) fakeMounts() {
	h.tool("unshare", `[ "$1" = -m ] || exit 9
shift
"$@"
rc=$?
for f in config admin.conf; do [ ! -e D/$f.host ] || mv D/$f.host D/$f; done
rm -rf D/scratch/*
exit $rc`)
	h.tool("mount", `case "$1" in
-t) exit 0 ;;
--bind) mv "$3" "$3.host" && cp "$2" "$3" ;;
esac`)
}

func (h *vipHost) withRealMounts() {
	h.t.Helper()
	if out, err := exec.Command("unshare", "-m", "mount", "-t", "tmpfs", "tmpfs", h.dir+"/scratch").CombinedOutput(); err != nil {
		h.t.Skipf("no mount namespaces here: %v: %s", err, out)
	}
	for _, name := range []string{"unshare", "mount"} {
		if err := os.Remove(filepath.Join(h.dir, name)); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *vipHost) file(name, content string) {
	h.t.Helper()
	// Whole at once: the script reads it meanwhile.
	tmp := filepath.Join(h.dir, name+".new")
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(h.dir, name)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *vipHost) tool(name, body string) {
	h.t.Helper()
	path := filepath.Join(h.dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+strings.ReplaceAll(body, "D/", h.dir+"/")+"\n"), 0o700); err != nil { //nolint:gosec // a stub to run
		h.t.Fatal(err)
	}
}

// script is the script of a move, on the node's files.
func (h *vipHost) script(v *apiVIP, m *vipMove, resume bool) string {
	h.t.Helper()
	script := vipScript(v, m, resume, h.gives)
	for from, to := range map[string]string{
		"TOOL=/usr/local/bin/k4all-upgrade":                "TOOL=" + h.dir + "/k4all-upgrade",
		"MANIFEST=/etc/kubernetes/manifests/kube-vip.yaml": "MANIFEST=" + h.dir + "/manifest",
		"CONFIG=/etc/k4all-config.yaml":                    "CONFIG=" + h.dir + "/config",
		"ADMIN=/etc/kubernetes/admin.conf":                 "ADMIN=" + h.dir + "/admin.conf",
		"SCRATCH=/tmp":                                     "SCRATCH=" + h.dir + "/scratch",
		"ASIDE=/etc/kubernetes/kube-vip.yaml.k4all-aside":  "ASIDE=" + h.dir + "/aside",
		"LOCK=/var/lib/k4all/upgrade/lock":                 "LOCK=" + h.dir + "/lock",
		"GIVE_SECONDS=15":                                  "GIVE_SECONDS=2",
		"BACK_SECONDS=45":                                  "BACK_SECONDS=2",
		"flock -w 20 9":                                    "flock -w 1 9",
		`export PATH="`:                                    `export PATH="` + h.dir + ":",
	} {
		if strings.Count(script, from) != 1 {
			h.t.Fatalf("the script has %q %d times", from, strings.Count(script, from))
		}
		script = strings.Replace(script, from, to, 1)
	}
	return script
}

// run runs the script; then is called once it said it is ready, and the
// script is ended when done accepts its last report.
func (h *vipHost) run(v *apiVIP, m *vipMove, resume bool, then func(), done func(vipReport) bool) vipReport {
	h.t.Helper()
	script := h.script(v, m, resume)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	log := filepath.Join(h.dir, "log")
	out, err := os.Create(log)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()
	defer func() { cancel(); <-ended }()
	report := func() vipReport {
		raw, _ := os.ReadFile(log)
		text, _ := runnerResult(string(raw))
		return parsedVIPReport(h.t, text)
	}
	for {
		over := false
		select {
		case <-ended:
			over = true
		case <-time.After(10 * time.Millisecond):
		}
		rep := report()
		if rep.State == vipRefused {
			return rep
		}
		if rep.State == vipReady {
			if then != nil {
				then()
				then = nil
			} else if done(rep) {
				return rep
			}
		}
		if over {
			h.t.Fatalf("the script ended: %+v\n%s", rep, stderr.String())
		}
	}
}

// The script follows the default route in both directions, with the host's
// own tool, and says so once the VIP answers.
func TestVIPScript_FollowsTheAddress(t *testing.T) {
	v := apiVIPOf(haOf(haKubeVIP, "auto"))
	m := &vipMove{From: labNIC, To: labBridge, Follow: true}
	t.Run("to the bridge", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		h.run(v, m, false, func() { h.file("route", labBridge) }, func(r vipReport) bool { return r.followed(m, labBridge) })
	})
	t.Run("and back, when nmstate takes the node back", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		h.run(v, m, false, func() { h.file("route", labBridge) }, func(r vipReport) bool {
			if r.followed(m, labBridge) {
				h.file("route", labNIC)
			}
			return r.followed(m, labNIC) && fileLines(t, filepath.Join(h.dir, "writes")) == 2
		})
	})
	t.Run("the address moved before the script started", func(t *testing.T) {
		h := newVIPHost(t, labBridge, labNIC)
		h.run(v, m, true, nil, func(r vipReport) bool { return r.followed(m, labBridge) })
	})
	for name, prepare := range map[string]func(h *vipHost){"": func(*vipHost) {}, ", with real mounts": (*vipHost).withRealMounts} {
		t.Run("with the API server gone while the address moves"+name, func(t *testing.T) {
			h := newVIPHost(t, labNIC, labNIC)
			prepare(h)
			before, _ := os.ReadFile(filepath.Join(h.dir, "config"))
			h.run(v, m, false, func() { h.file("api-down", ""); h.file("route", labBridge) }, func(r vipReport) bool { return r.followed(m, labBridge) })
			after, _ := os.ReadFile(filepath.Join(h.dir, "config"))
			if left, _ := os.ReadDir(filepath.Join(h.dir, "scratch")); !bytes.Equal(before, after) || len(left) != 0 {
				t.Errorf("the host's file %q, and %d files left", after, len(left))
			}
		})
	}
	t.Run("another default route in between is not followed", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		h.run(v, m, false, func() { h.file("route", "ens20") }, func(r vipReport) bool { return r.Default == "ens20" && r.Interface == labNIC && r.Answers })
	})
	t.Run("a VIP that does not answer has not followed", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		rep := h.run(v, m, false, func() { h.file("dead", ""); h.file("route", labBridge) },
			func(r vipReport) bool { return r.Interface == labBridge && !r.Answers })
		if rep.followed(m, labBridge) || !strings.Contains(rep.text(), "does not answer") {
			t.Errorf("%+v: %s", rep, rep.text())
		}
	})
	t.Run("a VIP on the dead NIC is saved by giving the address back", func(t *testing.T) {
		h := newVIPHost(t, labBridge, labNIC)
		h.file("dead", "")
		back := &vipMove{From: labBridge, To: labNIC, Follow: true}
		h.run(v, back, false, func() { h.file("route", labNIC); _ = os.Remove(filepath.Join(h.dir, "dead")) },
			func(r vipReport) bool { return r.followed(back, labNIC) })
	})
}

func (h *vipHost) has(name string) bool {
	_, err := os.Stat(filepath.Join(h.dir, name))
	return err == nil
}

func (h *vipHost) waitFor(what string, is func() bool) {
	h.t.Helper()
	for range 1000 {
		if is() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatal("never: " + what)
}

// inPlace: kube-vip's manifest names iface in its place, and nothing is aside.
func (h *vipHost) inPlace(iface string) {
	h.t.Helper()
	manifest, _ := os.ReadFile(filepath.Join(h.dir, "manifest"))
	if string(manifest) != "vip_interface="+iface+"\n" || h.has("aside") {
		h.t.Errorf("the manifest %q, one aside: %t", manifest, h.has("aside"))
	}
}

// lock is held as by a hop of k4all-upgrade, until the test ends.
func (h *vipHost) lock() {
	h.t.Helper()
	f, err := os.Create(filepath.Join(h.dir, "lock"))
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // a file descriptor fits
		h.t.Fatal(err)
	}
}

// Before it is ready, a script that gives has made kube-vip give the VIP up,
// and its manifest is back: nothing of it is left to do once the network
// changes.
func TestVIPScript_GivesTheVIPAway(t *testing.T) {
	v := apiVIPOf(haOf(haKubeVIP, "auto"))
	m := &vipMove{From: labNIC, To: labBridge, Follow: true}
	ready := func(vipReport) bool { return true }
	t.Run("another node takes it", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		h.gives = true
		h.file("others", "")
		rep := h.run(v, m, false, func() {
			if !h.has("given") {
				t.Error("ready, and no other node has the VIP")
			}
			h.inPlace(labNIC)
			h.file("route", labBridge)
		}, func(r vipReport) bool { return r.followed(m, labBridge) })
		if rep.Gave != "another node has it now" {
			t.Errorf("%+v", rep)
		}
		h.inPlace(labBridge)
	})
	t.Run("no other node takes it", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		h.gives = true
		if rep := h.run(v, m, false, nil, ready); !strings.Contains(rep.Gave, "no: it answered on no other node") || !h.has("was-away") {
			t.Errorf("%+v", rep)
		}
		h.inPlace(labNIC)
	})
	// answersAgain: the VIP answers until the manifest is away, and again after
	// some tries once it is back.
	answersAgain := func(h *vipHost, tries int) {
		h.gives = true
		h.tool("curl", fmt.Sprintf(`[ -e D/was-away ] || exit 0
[ -e D/manifest ] || exit 7
echo try >>D/tries
[ "$(grep -c . D/tries)" -gt %d ]`, tries))
	}
	t.Run("no other node takes it, and it comes back later", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		answersAgain(h, 2)
		h.run(v, m, false, func() {
			if n := fileLines(t, filepath.Join(h.dir, "tries")); n < 3 {
				t.Errorf("ready with the VIP on no node, after %d tries", n)
			}
		}, ready)
		h.inPlace(labNIC)
	})
	t.Run("no other node takes it, and it does not come back", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		answersAgain(h, 1000000)
		if rep := h.run(v, m, false, nil, ready); rep.State != vipRefused || !strings.Contains(rep.Why, "on no node") || !strings.Contains(rep.Why, kubeVIPLease) {
			t.Errorf("%+v", rep)
		}
		h.inPlace(labNIC)
	})
	t.Run("an API server that is not ready has not taken it", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		h.gives = true
		h.file("others", "")
		h.file("sick", "")
		if rep := h.run(v, m, false, nil, ready); rep.State != vipRefused || !strings.Contains(rep.Gave, "no: it answered on no other node") {
			t.Errorf("%+v", rep)
		}
	})
	t.Run("a manifest that does not go back", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		h.gives = true
		h.file("others", "")
		h.tool("mv", `[ "$1" != -n ] || { echo "mv: read-only" >&2; exit 1; }
exec /bin/mv "$@"`)
		if rep := h.run(v, m, false, nil, ready); rep.State != vipRefused || !strings.Contains(rep.Why, "move "+h.dir+"/aside to ") || !strings.Contains(rep.Why, "read-only") {
			t.Errorf("%+v", rep)
		}
	})
	t.Run("a hop that gives it away while a pod only checks", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		h.run(v, m, false, func() {
			h.lock()
			if err := os.Rename(filepath.Join(h.dir, "manifest"), filepath.Join(h.dir, "aside")); err != nil {
				t.Fatal(err)
			}
		}, func(r vipReport) bool { return r.Interface == "" && r.Answers })
		if h.has("manifest") || h.has("writes") {
			t.Error("the pod wrote the manifest that the hop has aside")
		}
	})
	for _, tt := range []struct {
		name  string
		spoil func(h *vipHost)
		keeps bool
		want  string
	}{
		{name: "a pod that only checks", keeps: true, spoil: func(*vipHost) {}},
		{name: "a k4all-upgrade that does not know the file", want: "would not put the manifest back", spoil: func(h *vipHost) {
			h.tool("k4all-upgrade", `echo "vip_interface=$(cat D/route)"`)
		}},
		{name: "no agent of k4all-upgrade", want: "would not put the manifest back", spoil: func(h *vipHost) { h.file("no-agent", "") }},
		{name: "a hop at work", want: "k4all-upgrade is at work", spoil: (*vipHost).lock},
		{name: "the VIP on another node already", want: "another node has it already", spoil: func(h *vipHost) { h.file("given", "") }},
	} {
		t.Run(tt.name+" moves nothing", func(t *testing.T) {
			h := newVIPHost(t, labNIC, labNIC)
			h.gives = !tt.keeps
			h.file("others", "")
			tt.spoil(h)
			if rep := h.run(v, m, false, nil, ready); !strings.Contains(rep.Gave, tt.want) || (tt.want == "") != (rep.Gave == "") {
				t.Errorf("%+v, want %q", rep, tt.want)
			}
			if h.has("was-away") {
				t.Error("the manifest was away")
			}
			h.inPlace(labNIC)
		})
	}
	t.Run("a manifest written meanwhile stays", func(t *testing.T) {
		h := newVIPHost(t, labBridge, labNIC)
		h.gives = true
		// The host's own tool would write it again: not for a kube-vip set by hand.
		h.tool("sleep", `[ ! -e D/aside ] || echo vip_interface=ens20 >D/manifest
exec /bin/sleep 0.02`)
		h.run(v, &vipMove{From: labBridge, To: labNIC}, false, nil, func(r vipReport) bool { return r.Interface == "ens20" })
		h.inPlace("ens20")
	})
}

// The end of the pod in the middle: its TERM puts the manifest back. After a
// KILL k4all-upgrade does, or the next pod, but not while a hop is at work,
// whose file it may be.
func TestVIPScript_EndedWhileItGivesTheVIPAway(t *testing.T) {
	v := apiVIPOf(haOf(haKubeVIP, "auto"))
	m := &vipMove{From: labNIC, To: labBridge, Follow: true}
	interrupted := func(t *testing.T, sig syscall.Signal) *vipHost {
		h := newVIPHost(t, labNIC, labNIC)
		h.gives = true
		cmd := exec.Command("sh", "-c", strings.Replace(h.script(v, m, false), "GIVE_SECONDS=2", "GIVE_SECONDS=60", 1))
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		h.waitFor("the manifest is away", func() bool { return h.has("aside") })
		_ = cmd.Process.Signal(sig)
		_ = cmd.Wait()
		return h
	}
	t.Run("TERM", func(t *testing.T) {
		interrupted(t, syscall.SIGTERM).inPlace(labNIC)
	})
	for name, resume := range map[string]bool{"KILL, then a pod that checks": false, "KILL, then a pod that goes on after the move": true} {
		t.Run(name, func(t *testing.T) {
			h := interrupted(t, syscall.SIGKILL)
			if !h.has("aside") || h.has("manifest") {
				t.Fatal("the manifest is not aside after a KILL")
			}
			h.gives = false
			if rep := h.run(v, m, resume, nil, func(vipReport) bool { return true }); rep.State != vipReady {
				t.Errorf("%+v", rep)
			}
			h.inPlace(labNIC)
		})
	}
	t.Run("a hop's file", func(t *testing.T) {
		h := newVIPHost(t, labNIC, labNIC)
		if err := os.Rename(filepath.Join(h.dir, "manifest"), filepath.Join(h.dir, "aside")); err != nil {
			t.Fatal(err)
		}
		h.lock()
		if rep := h.run(v, m, false, nil, func(vipReport) bool { return true }); rep.State != vipRefused || !strings.Contains(rep.Why, "an upgrade of k4all is at work") ||
			!h.has("aside") || h.has("manifest") {
			t.Errorf("%+v, aside: %t", rep, h.has("aside"))
		}
	})
}

func fileLines(t *testing.T, path string) int {
	t.Helper()
	raw, _ := os.ReadFile(path)
	return strings.Count(string(raw), "\n")
}

// Before the address moves, whatever would leave the VIP behind is refused.
func TestVIPScript_Refuses(t *testing.T) {
	auto := apiVIPOf(haOf(haKubeVIP, "auto"))
	move := &vipMove{From: labNIC, To: labBridge, Follow: true}
	back := &vipMove{From: labBridge, To: labNIC}
	tests := []struct {
		name  string
		v     *apiVIP
		m     *vipMove
		held  string
		spoil func(h *vipHost)
		want  string
	}{
		{name: "no host tool", v: auto, m: move, held: labNIC, spoil: func(h *vipHost) { _ = os.Remove(h.dir + "/k4all-upgrade") }, want: "no k4all-upgrade"},
		{name: "a tool without the command", v: auto, m: move, held: labNIC, spoil: func(h *vipHost) { h.file("broken", "no such command\n") }, want: "fails on the node: no such command"},
		{name: "a tool that says another interface", v: auto, m: move, held: labNIC,
			spoil: func(h *vipHost) { h.tool("k4all-upgrade", "echo vip_interface=ens20") }, want: "says ens20 for the VIP"},
		{name: "a tool that says nothing without the API", v: auto, m: move, held: labNIC,
			spoil: func(h *vipHost) {
				h.tool("k4all-upgrade", `grep -q "the cluster's" D/admin.conf && echo "vip_interface=$(cat D/route)"; exit 0`)
			}, want: "with no API server to ask, says no interface for the VIP"},
		{name: "a node that takes no mounts", v: auto, m: move, held: labNIC,
			spoil: func(h *vipHost) { h.tool("mount", "echo mount: permission denied >&2; exit 32") }, want: "permission denied"},
		{name: "no manifest", v: auto, m: move, held: labNIC, spoil: func(h *vipHost) { _ = os.Remove(h.dir + "/manifest") }, want: "run k4all-upgrade kube-vip-manifest --write"},
		{name: "a VIP on a third interface", v: auto, m: move, held: "ens20", want: "announces the VIP on ens20"},
		{name: "another default route", v: auto, m: move, held: labNIC, spoil: func(h *vipHost) { h.file("route", "ens20") }, want: "goes through ens20"},
		{name: "a VIP that does not answer", v: auto, m: move, held: labNIC, spoil: func(h *vipHost) { h.file("dead", "") }, want: "does not answer from the node already"},
		{name: "keepalived, also where the address goes", v: apiVIPOf(haOf(haKeepalived, "")), m: back, held: labNIC,
			spoil: func(h *vipHost) { h.file("route", labBridge) }, want: "wiki/Keepalived-to-kube-vip"},
		{name: "a kube-vip set by hand to the bridge that goes", v: apiVIPOf(haOf(haKubeVIP, labBridge)), m: back, held: labBridge,
			spoil: func(h *vipHost) { h.file("route", labBridge) }, want: "set ha.interface to auto"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newVIPHost(t, labNIC, tt.held)
			if tt.spoil != nil {
				tt.spoil(h)
			}
			rep := h.run(tt.v, tt.m, false, nil, func(vipReport) bool { return true })
			if rep.State != vipRefused || !strings.Contains(rep.Why, tt.want) {
				t.Errorf("%+v, want refused: %q", rep, tt.want)
			}
			if fileLines(t, filepath.Join(h.dir, "writes")) != 0 {
				t.Error("the manifest was written")
			}
		})
	}
}

// vipLab is a networkLab on an HA cluster, whose nodes answer for the VIP.
type vipLab struct {
	*networkLab
	// says is what each pod's script printed last, by node.
	says map[string]string
}

func newVIPLab(t *testing.T, ha k4allv1alpha1.HAConfig, nodes ...*corev1.Node) *vipLab {
	t.Helper()
	lab := &vipLab{networkLab: newNetworkLab(t, true, nodes...), says: map[string]string{}}
	lab.now = time.Now().Truncate(time.Second)
	config := &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "a-network-vip"}}
	config.Spec.Cluster.HA = ha
	config.Spec.Networking.CNI.Type = calicoCNI
	lab.create(config)
	lab.r.Runner = &NodeRunner{Client: lab.c, Namespace: metav1.NamespaceDefault, Logs: func(ctx context.Context, namespace, name string) (string, error) {
		pod := &corev1.Pod{}
		if err := lab.c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pod); err != nil {
			return "", err
		}
		return lab.says[pod.Spec.NodeName], nil
	}}
	t.Cleanup(func() {
		ctx := context.Background()
		_ = lab.c.Delete(ctx, config)
		_ = lab.c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(metav1.NamespaceDefault), client.HasLabels{vipLabel}, client.GracePeriodSeconds(0))
		_ = lab.c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace("kube-system"), client.MatchingLabels{"test": haKubeVIP}, client.GracePeriodSeconds(0))
	})
	for _, n := range nodes {
		lab.reports(n.Name, plainNode())
	}
	return lab
}

// pod is the pod that follows the VIP on a node; nil without one. Its
// kubelet runs it.
func (l *vipLab) pod(node string) *corev1.Pod {
	l.t.Helper()
	pods := &corev1.PodList{}
	if err := l.c.List(context.Background(), pods, client.InNamespace(metav1.NamespaceDefault), client.HasLabels{vipLabel}); err != nil {
		l.t.Fatal(err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName != node || pod.DeletionTimestamp != nil {
			continue
		}
		if pod.Status.Phase != corev1.PodRunning {
			pod.Status.Phase = corev1.PodRunning
			if err := l.c.Status().Update(context.Background(), pod); err != nil {
				l.t.Fatal(err)
			}
		}
		return pod
	}
	return nil
}

// gone plays the kubelet ending the deleted pods.
func (l *vipLab) gone() {
	l.t.Helper()
	pods := &corev1.PodList{}
	if err := l.c.List(context.Background(), pods, client.InNamespace(metav1.NamespaceDefault), client.HasLabels{vipLabel}); err != nil {
		l.t.Fatal(err)
	}
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp != nil {
			_ = l.c.Delete(context.Background(), &pods.Items[i], client.GracePeriodSeconds(0))
		}
	}
}

// say is what the script on vipCP prints, once its pod runs.
func (l *vipLab) say(state, dev, iface string, answers bool, why string) {
	l.t.Helper()
	l.sayOn(vipCP, state, dev, iface, answers, why)
}

// sayOn is say on a node, whose kubelet runs kube-vip as its manifest says.
func (l *vipLab) sayOn(node, state, dev, iface string, answers bool, why string) {
	l.t.Helper()
	l.pod(node)
	l.kubeVIP(node, iface, true)
	l.says[node] = fmt.Sprintf("%s{\"state\":%q,\"default\":%q,\"interface\":%q,\"answers\":%t,\"why\":%q}\n", runnerResultMarker, state, dev, iface, answers, why)
}

// kubeVIP plays the kubelet: kube-vip's static pod on a node, as the API
// server shows it, with vip_interface iface.
func (l *vipLab) kubeVIP(node, iface string, ready bool) {
	l.t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{}
	err := l.c.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: "kube-vip-" + node}, pod)
	if client.IgnoreNotFound(err) != nil {
		l.t.Fatal(err)
	}
	if err != nil || pod.Spec.Containers[0].Env[0].Value != iface {
		if err == nil {
			_ = l.c.Delete(ctx, pod, client.GracePeriodSeconds(0))
		}
		pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "kube-vip-" + node, Namespace: "kube-system", Labels: map[string]string{"test": haKubeVIP}},
			Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "kube-vip", Image: "kube-vip",
				Env: []corev1.EnvVar{{Name: "vip_interface", Value: iface}}}}}}
		l.create(pod)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	if ready {
		pod.Status.Conditions[0].Status = corev1.ConditionTrue
	}
	if err := l.c.Status().Update(ctx, pod); err != nil {
		l.t.Fatal(err)
	}
}

func vipAnnotation(nncp *unstructured.Unstructured) string {
	return nncp.GetAnnotations()[networkVIPAnnotation]
}

// The address of a control plane moves only once its pod is ready to move
// the VIP, and the node is done only once the VIP answers where the address
// is; a new operator goes on from what the cluster says.
func TestNetwork_APIVIPFollowsTheAddress(t *testing.T) {
	lab := newVIPLab(t, haOf(haKubeVIP, "auto"), labNode(vipWorker, false), labNode(vipCP, true), labNode(vipCP2, true))
	b := mainBridge()
	lab.create(&b)
	lab.reconcile()
	if lab.nncp(vipWorker) != nil || lab.pod(vipWorker) != nil || lab.pod(vipCP) == nil || lab.pod(vipCP2) == nil {
		t.Fatal("the control planes are checked before the first address moves, a worker's too")
	}
	if s := bridgeNode(lab.bridge(labBridge), vipWorker); s.Reason != k4allv1alpha1.NetworkReasonMovesVIP || s.Message != vipPreparesAllMessage {
		t.Errorf("the worker meanwhile: %+v", s)
	}
	lab.sayOn(vipCP2, vipReady, labNIC, labNIC, true, "")
	lab.reconcile()
	if lab.nncp(vipWorker) != nil {
		t.Fatal("the worker's address moved with a control plane unchecked")
	}
	lab.say(vipReady, labNIC, labNIC, true, "")
	lab.reconcile()
	if lab.nncp(vipWorker) == nil || lab.pod(vipWorker) != nil {
		t.Fatal("a worker announces no VIP: its NNCP is written once the control planes are checked")
	}
	lab.enacts(vipWorker, "Available", "")
	// The pods of the check may be too old at the node's turn.
	lab.says = map[string]string{}
	lab.now = lab.now.Add(vipReadyFor + time.Minute)
	lab.reconcile()
	lab.gone()
	lab.now = time.Now()
	if after := lab.reconcile(); after > vipPoll {
		t.Errorf("looked at again after %s", after)
	}
	if lab.pod(vipCP) == nil || lab.nncp(vipCP) != nil {
		t.Fatal("the pod starts before the address moves")
	}
	if s := bridgeNode(lab.bridge(labBridge), vipCP); s.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		s.Reason != k4allv1alpha1.NetworkReasonMovesVIP || s.Message != vipPreparesMessage {
		t.Errorf("while it is checked: %+v", s)
	}
	lab.reconcile()
	if lab.nncp(vipCP) != nil {
		t.Fatal("the address moved before the pod was ready")
	}

	lab.sayOn(vipCP2, vipReady, labNIC, labNIC, true, "")
	lab.say(vipReady, labNIC, labNIC, true, "")
	lab.reconcile()
	if nncp := lab.nncp(vipCP); nncp == nil || !strings.Contains(vipAnnotation(nncp), `"to":"br0"`) {
		t.Fatalf("the NNCP of the control plane: %v", nncp)
	}
	lab.enacts(vipCP, "Available", "")
	lab.reports(vipCP, carryingNode())
	lab.say(vipReady, labBridge, labNIC, false, "")
	// A new operator.
	lab.r = &NetworkReconciler{Client: lab.c, APIReader: lab.c, Now: lab.r.Now, Runner: lab.r.Runner}
	lab.reconcile()
	if s := bridgeNode(lab.bridge(labBridge), vipCP); s.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		s.Reason != k4allv1alpha1.NetworkReasonMovesVIP || s.Message != vipFollowsMessage {
		t.Errorf("while the VIP follows: %+v", s)
	}
	if lab.nncp(vipCP2) != nil {
		t.Fatal("the next control plane started before the VIP followed on this one")
	}

	lab.say(vipReady, labBridge, labBridge, true, "")
	lab.reconcile()
	if s := bridgeNode(lab.bridge(labBridge), vipCP); s.Phase != k4allv1alpha1.NetworkPhaseReady || s.Reason != "" {
		t.Errorf("once the VIP followed: %+v", s)
	}
	if lab.pod(vipCP) != nil || vipAnnotation(lab.nncp(vipCP)) != "" {
		t.Error("the pod or the move stays")
	}
	if lab.pod(vipCP2) == nil {
		t.Error("the next control plane was not started")
	}
}

// The VIP answers from another control plane too: the next one starts only
// once kube-vip runs again on the node, with the new manifest.
func TestNetwork_NextControlPlaneWaitsForKubeVIP(t *testing.T) {
	lab := newVIPLab(t, haOf(haKubeVIP, "auto"), labNode(vipCP, true), labNode(vipCP2, true))
	b := mainBridge()
	lab.create(&b)
	steps := func(iface string, kubeVIP func()) {
		t.Helper()
		for range 3 {
			lab.reconcile()
			lab.gone()
			lab.sayOn(vipCP2, vipReady, labNIC, labNIC, true, "")
			lab.sayOn(vipCP, vipReady, iface, iface, true, "")
			kubeVIP()
		}
	}
	steps(labNIC, func() {})
	lab.enacts(vipCP, "Available", "")
	lab.reports(vipCP, carryingNode())
	for name, kubeVIP := range map[string]func(){
		"the pod of before": func() { lab.kubeVIP(vipCP, labNIC, true) },
		"it starts":         func() { lab.kubeVIP(vipCP, labBridge, false) },
		"it is not there yet": func() {
			_ = lab.c.DeleteAllOf(context.Background(), &corev1.Pod{}, client.InNamespace("kube-system"),
				client.MatchingFields{"metadata.name": "kube-vip-" + vipCP}, client.GracePeriodSeconds(0))
		},
	} {
		// The first reconcile must not see it running.
		lab.sayOn(vipCP, vipReady, labBridge, labBridge, true, "")
		kubeVIP()
		steps(labBridge, kubeVIP)
		if s := bridgeNode(lab.bridge(labBridge), vipCP); lab.nncp(vipCP2) != nil || s.Reason != k4allv1alpha1.NetworkReasonMovesVIP || s.Message != kubeVIPStartsMessage {
			t.Fatalf("%s: the next node's NNCP %t, this node %+v", name, lab.nncp(vipCP2) != nil, s)
		}
	}
	lab.now = lab.now.Add(networkApplyTimeout + time.Minute)
	lab.kubeVIP(vipCP, labBridge, false)
	lab.reconcile()
	if s := bridgeNode(lab.bridge(labBridge), vipCP); s.Reason != k4allv1alpha1.NetworkReasonVIPNotMoved ||
		!strings.Contains(s.Message, "`kubectl -n kube-system describe pod kube-vip-"+vipCP+"`") {
		t.Errorf("it does not come back: %+v", s)
	}
	lab.now = time.Now()
	steps(labBridge, func() {})
	if lab.nncp(vipCP2) == nil {
		t.Errorf("kube-vip runs, and the next node did not start: %+v", bridgeNode(lab.bridge(labBridge), vipCP2))
	}
}

// ciliumAgentsLab is a vipLab whose Cilium k4all manages: cilium-config names
// labBridge, and every agent started before that.
func ciliumAgentsLab(t *testing.T, nodes ...*corev1.Node) *vipLab {
	t.Helper()
	ctx := context.Background()
	lab := newVIPLab(t, haOf(haKubeVIP, "auto"), nodes...)
	config := &k4allv1alpha1.ClusterConfig{}
	if err := lab.c.Get(ctx, types.NamespacedName{Name: "a-network-vip"}, config); err != nil {
		t.Fatal(err)
	}
	config.Spec.Networking.CNI.Type = ciliumCNI
	if err := lab.c.Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	release := &k4allv1alpha1.ReleaseManifest{ObjectMeta: metav1.ObjectMeta{Name: "network-cilium"}}
	release.Spec.Components = map[string]k4allv1alpha1.ComponentSpec{ciliumCNI: {Type: k4allv1alpha1.ComponentTypeHelm, Namespace: "kube-system"}}
	lab.create(release)
	data := map[string]string{"devices": labBridge, "force-device-detection": "true"}
	raw, _ := json.Marshal(data)
	sum := sha256.Sum256(raw)
	at := lab.now.UTC().Format(time.RFC3339)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cilium-config", Namespace: "kube-system", Annotations: map[string]string{
		"k4all.magesgate.com/config-hash":         hex.EncodeToString(sum[:]),
		"k4all.magesgate.com/config-changed-at":   at,
		"k4all.magesgate.com/config-changed-keys": `{"bridge-devices":"` + at + `"}`,
		"k4all.magesgate.com/bridge-devices":      labBridge,
	}}, Data: data}
	lab.create(cm)
	t.Cleanup(func() {
		_ = lab.c.Delete(ctx, release)
		_ = lab.c.Delete(ctx, cm)
		_ = lab.c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace("kube-system"), client.MatchingLabels{"k8s-app": "cilium"}, client.GracePeriodSeconds(0))
	})
	for _, n := range nodes {
		lab.startsAgent(n.Name, "a", lab.now.Add(-time.Hour), true)
	}
	return lab
}

// startsAgent plays the DaemonSet and the kubelet: an agent on a node.
func (l *vipLab) startsAgent(node, id string, at time.Time, ready bool) {
	l.t.Helper()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cilium-" + node + "-" + id, Namespace: "kube-system", Labels: map[string]string{"k8s-app": "cilium"}},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "cilium-agent", Image: "cilium"}}}}
	l.create(pod)
	l.agentReady(node, id, at, ready)
}

func (l *vipLab) agentReady(node, id string, at time.Time, ready bool) {
	l.t.Helper()
	pod := &corev1.Pod{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Namespace: "kube-system", Name: "cilium-" + node + "-" + id}, pod); err != nil {
		l.t.Fatal(err)
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "cilium-agent",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(at)}}}}
	if err := l.c.Status().Update(context.Background(), pod); err != nil {
		l.t.Fatal(err)
	}
}

// restarted are the nodes whose first agent k4all deleted, whose kubelet ends
// it.
func (l *vipLab) restarted() []string {
	l.t.Helper()
	pods := &corev1.PodList{}
	if err := l.c.List(context.Background(), pods, client.InNamespace("kube-system"), client.MatchingLabels{"k8s-app": "cilium"}); err != nil {
		l.t.Fatal(err)
	}
	var out []string
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp != nil {
			out = append(out, pods.Items[i].Spec.NodeName)
			_ = l.c.Delete(context.Background(), &pods.Items[i], client.GracePeriodSeconds(0))
		}
	}
	return out
}

func (l *vipLab) expect(step, node, phase, reason string) {
	l.t.Helper()
	if s := bridgeNode(l.bridge(labBridge), node); s.Phase != phase || s.Reason != reason || !s.CarriesNodeAddress {
		l.t.Errorf("%s: node %s: %+v, want %s %s", step, node, s, phase, reason)
	}
}

// Where k4all manages Cilium, each node's agent is restarted in the node's
// turn, once every control plane said that the API VIP can follow; its
// address moves once the new agent is ready, and only then is the next
// node's agent restarted.
func TestNetwork_CiliumAgentsRestartInTheNodesTurn(t *testing.T) {
	const applying, pending, restarts, turn = k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkPhasePending,
		k4allv1alpha1.NetworkReasonRestartsCilium, k4allv1alpha1.NetworkReasonWaitsForTurn
	lab := ciliumAgentsLab(t, labNode(vipWorker, false), labNode(vipCP, true), labNode(vipCP2, true))
	b := mainBridge()
	lab.create(&b)
	lab.reconcile()
	if got := lab.restarted(); got != nil || lab.pod(vipCP) == nil || lab.pod(vipCP2) == nil {
		t.Fatalf("the agents of %v restarted before the control planes were checked", got)
	}
	lab.expect("the check", vipWorker, applying, k4allv1alpha1.NetworkReasonMovesVIP)
	lab.sayOn(vipCP, vipReady, labNIC, labNIC, true, "")
	lab.sayOn(vipCP2, vipReady, labNIC, labNIC, true, "")
	lab.reconcile()
	if got := lab.restarted(); !slices.Equal(got, []string{vipWorker}) {
		t.Fatalf("the agents of %v restarted, want the worker's", got)
	}
	for _, step := range []string{"without a pod", "the new pod starts"} {
		lab.expect(step, vipWorker, applying, restarts)
		lab.expect(step, vipCP, pending, turn)
		if step == "without a pod" {
			lab.startsAgent(vipWorker, "b", lab.now, false)
		}
		// A new operator.
		lab.r = &NetworkReconciler{Client: lab.c, APIReader: lab.c, Now: lab.r.Now, Runner: lab.r.Runner}
		lab.reconcile()
		if got := lab.restarted(); got != nil || lab.nncp(vipWorker) != nil {
			t.Fatalf("%s: restarted %v, NNCP %v", step, got, lab.nncp(vipWorker))
		}
	}
	lab.agentReady(vipWorker, "b", lab.now, true)
	lab.reconcile()
	if got := lab.restarted(); got != nil || lab.nncp(vipWorker) == nil {
		t.Fatalf("the agent is ready: restarted %v, NNCP %v", got, lab.nncp(vipWorker))
	}
	lab.enacts(vipWorker, "Progressing", "")
	lab.reconcile()
	if got := lab.restarted(); got != nil {
		t.Fatalf("the agents of %v restarted while nmstate is at the worker", got)
	}
	lab.enacts(vipWorker, "Available", "")
	lab.reports(vipWorker, carryingNode())
	lab.reconcile()
	if got := lab.restarted(); !slices.Equal(got, []string{vipCP}) {
		t.Fatalf("the agents of %v restarted, want the first control plane's", got)
	}
	lab.expect("the worker is done", vipWorker, k4allv1alpha1.NetworkPhaseReady, "")

	// It does not come back.
	lab.now = lab.now.Add(hooks.CiliumAgentTimeout + time.Second)
	lab.reconcile()
	lab.expect("the agent is late", vipCP, k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonCiliumNotReady)
	lab.expect("the agent is late", vipCP2, pending, k4allv1alpha1.NetworkReasonStoppedByFailure)
	if got := lab.restarted(); got != nil || lab.nncp(vipCP) != nil || lab.nncp(vipCP2) != nil {
		t.Fatalf("after the failure: restarted %v, or an address moved", got)
	}
	// It does after all.
	lab.startsAgent(vipCP, "b", lab.now, true)
	// The pods of the check are too old meanwhile, and are made again.
	for range 3 {
		lab.reconcile()
		lab.gone()
		lab.sayOn(vipCP, vipReady, labNIC, labNIC, true, "")
		lab.sayOn(vipCP2, vipReady, labNIC, labNIC, true, "")
	}
	if lab.nncp(vipCP) == nil || lab.nncp(vipCP2) != nil {
		t.Error("the rollout did not go on with the first control plane alone")
	}
}

// Who restarts an agent does not matter: no node's address moves while one is
// away or the DaemonSet is rolled out, by an admin too. An address that goes
// back is not held for good.
func TestNetwork_NoAddressMovesWhileACiliumAgentIsAway(t *testing.T) {
	ctx := context.Background()
	lab := ciliumAgentsLab(t, labNode(vipWorker, false), labNode(vipCP, true))
	read := lab.now.Add(time.Minute)
	lab.agentReady(vipWorker, "a", read, true)
	lab.agentReady(vipCP, "a", read, false)
	labels := map[string]string{"k8s-app": "cilium"}
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "cilium", Namespace: "kube-system"}, Spec: appsv1.DaemonSetSpec{
		Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "cilium-agent", Image: "cilium"}}}}}}
	lab.create(ds)
	t.Cleanup(func() { _ = lab.c.Delete(ctx, ds) })
	rolledOut := func(updated int32) {
		t.Helper()
		ds.Status = appsv1.DaemonSetStatus{ObservedGeneration: ds.Generation, DesiredNumberScheduled: 2, CurrentNumberScheduled: 2, UpdatedNumberScheduled: updated}
		if err := lab.c.Status().Update(ctx, ds); err != nil {
			t.Fatal(err)
		}
	}
	steps := func() {
		t.Helper()
		for range 3 {
			lab.reconcile()
			lab.sayOn(vipCP, vipReady, labNIC, labNIC, true, "")
		}
	}
	waits := func(step string, want ...string) {
		t.Helper()
		steps()
		if lab.nncp(vipWorker) != nil || lab.nncp(vipCP) != nil {
			t.Fatalf("%s: an address moved", step)
		}
		lab.expect(step, vipWorker, k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonWaitsForCilium)
		for _, text := range want {
			if s := bridgeNode(lab.bridge(labBridge), vipWorker); !strings.Contains(s.Message, text) {
				t.Errorf("%s: %q, want %q", step, s.Message, text)
			}
		}
	}
	rolledOut(1)
	b := mainBridge()
	b.Annotations = confirmTimeout("2m")
	lab.create(&b)
	waits("an agent is away", "the agent of node vip-cp1 is not ready", "is being rolled out (1 of 2 agents are up to date)")
	lab.agentReady(vipCP, "a", read, true)
	waits("between two agents", "is being rolled out (1 of 2 agents are up to date)")
	rolledOut(2)
	steps()
	if lab.nncp(vipWorker) == nil {
		t.Fatalf("the rollout is over, and the address did not move: %+v", bridgeNode(lab.bridge(labBridge), vipWorker))
	}

	lab.agentReady(vipCP, "a", read, false)
	lab.enacts(vipWorker, "Available", "")
	lab.reports(vipWorker, carryingNode())
	steps()
	lab.expect("the next node", vipCP, k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonWaitsForCilium)
	if c := lab.bridge(labBridge).Status.Confirmation; c == nil || c.StoppedAt == nil || c.Deadline == nil || c.Deadline.Sub(c.StoppedAt.Time) != networkRepairTimeout {
		t.Errorf("half of the nodes moved, and nothing ends the wait: %+v", c)
	}
	if err := lab.c.Delete(ctx, lab.bridge(labBridge)); err != nil {
		t.Fatal(err)
	}
	written := lab.nncp(vipWorker).GetGeneration()
	steps()
	if s := bridgeNode(lab.bridge(labBridge), vipWorker); lab.nncp(vipWorker).GetGeneration() != written || !strings.Contains(s.Message, "the agent of node vip-cp1 is not ready") {
		t.Errorf("the address went back while an agent starts: %+v", s)
	}
	lab.now = lab.now.Add(hooks.CiliumAgentTimeout + time.Minute)
	steps()
	if lab.nncp(vipWorker).GetGeneration() == written {
		t.Error("an agent that does not come back holds the undoing for good")
	}
}

// A control plane whose VIP cannot follow keeps every agent as it is.
func TestNetwork_NoCiliumAgentRestartsWhenAVIPCannotFollow(t *testing.T) {
	lab := ciliumAgentsLab(t, labNode(vipCP, true), labNode(vipCP2, true))
	b := mainBridge()
	lab.create(&b)
	lab.reconcile()
	lab.sayOn(vipCP, vipReady, labNIC, labNIC, true, "")
	lab.sayOn(vipCP2, vipRefused, labNIC, labNIC, false, "no unshare")
	for range 2 {
		lab.reconcile()
		if got := lab.restarted(); got != nil {
			t.Fatalf("the agents of %v restarted", got)
		}
	}
	if s := bridgeNode(lab.bridge(labBridge), vipCP); s.Phase != k4allv1alpha1.NetworkPhasePending ||
		s.Reason != k4allv1alpha1.NetworkReasonStoppedByFailure || !strings.Contains(s.Message, "of node vip-cp2: no unshare") {
		t.Errorf("the first control plane: %+v", s)
	}
}

// The way back: the bridge is not gone before the VIP is on the NIC again,
// and a VIP that does not follow is a failure that says what to do.
func TestNetwork_APIVIPFollowsTheAddressBack(t *testing.T) {
	lab := newVIPLab(t, haOf(haKubeVIP, "auto"), labNode(vipCP, true))
	b := mainBridge()
	lab.create(&b)
	lab.reconcile()
	lab.say(vipReady, labNIC, labNIC, true, "")
	lab.reconcile()
	lab.enacts(vipCP, "Available", "")
	lab.reports(vipCP, carryingNode())
	lab.say(vipReady, labBridge, labBridge, true, "")
	lab.reconcile()
	lab.gone()

	if err := lab.c.Delete(context.Background(), lab.bridge(labBridge)); err != nil {
		t.Fatal(err)
	}
	written := lab.nncp(vipCP).GetGeneration()
	lab.reconcile()
	if lab.pod(vipCP) == nil || lab.nncp(vipCP).GetGeneration() != written {
		t.Fatal("the address goes back before the VIP can follow")
	}
	lab.reconcile()
	if lab.nncp(vipCP).GetGeneration() == written {
		t.Fatal("ready, and the address does not go back")
	}
	lab.enacts(vipCP, "Available", "")
	lab.reports(vipCP, plainNode())
	lab.say(vipReady, labNIC, labBridge, false, "the tool is locked")
	lab.reconcile()
	if s := bridgeNode(lab.bridge(labBridge), vipCP); s.Phase != k4allv1alpha1.NetworkPhaseApplying {
		t.Errorf("while the VIP goes back: %+v", s)
	}
	lab.now = lab.now.Add(networkApplyTimeout + time.Minute)
	lab.reconcile()
	if s := bridgeNode(lab.bridge(labBridge), vipCP); s.Phase != k4allv1alpha1.NetworkPhaseFailed ||
		!strings.Contains(s.Message, "the tool is locked") || !strings.Contains(s.Message, "k4all-upgrade kube-vip-manifest --write") {
		t.Errorf("a VIP that did not go back: %+v", s)
	}
	lab.say(vipReady, labNIC, labNIC, true, "")
	lab.reconcile()
	lab.reconcile()
	bridges := &k4allv1alpha1.NetworkBridgeList{}
	if err := lab.c.List(context.Background(), bridges); err != nil || len(bridges.Items) != 0 {
		t.Errorf("the bridge stays once the VIP is back: %v, %v", bridges.Items, err)
	}
	if lab.nncp(vipCP) != nil {
		t.Error("the NNCP stays with nothing to say")
	}
}

// nmstate took the node back: the step ends once the VIP is back too.
func TestNetwork_APIVIPAfterNmstateTookTheNodeBack(t *testing.T) {
	lab := newVIPLab(t, haOf(haKubeVIP, "auto"), labNode(vipCP, true))
	b := mainBridge()
	lab.create(&b)
	lab.reconcile()
	lab.say(vipReady, labNIC, labNIC, true, "")
	lab.reconcile()
	lab.enacts(vipCP, "Failing", "no gateway, rolling back")
	lab.say(vipReady, labNIC, labBridge, false, "")
	lab.reconcile()
	if s := bridgeNode(lab.bridge(labBridge), vipCP); s.Phase != k4allv1alpha1.NetworkPhaseApplying || s.Reason != k4allv1alpha1.NetworkReasonMovesVIP {
		t.Errorf("before the VIP is back: %+v", s)
	}
	lab.say(vipReady, labNIC, labNIC, true, "")
	lab.reconcile()
	if s := bridgeNode(lab.bridge(labBridge), vipCP); s.Phase != k4allv1alpha1.NetworkPhaseRolledBack || s.Reason != k4allv1alpha1.NetworkReasonApplyFailed {
		t.Errorf("after: %+v", s)
	}
}

// A node that cannot move the VIP keeps its address: nothing is written, the
// rollout stops there, and the node is checked again later.
func TestNetwork_APIVIPRefusedOnTheNode(t *testing.T) {
	lab := newVIPLab(t, haOf(haKubeVIP, "auto"), labNode(vipCP, true), labNode(vipCP2, true))
	b := mainBridge()
	lab.create(&b)
	lab.reconcile()
	lab.say(vipRefused, labNIC, labNIC, false, "the node has no k4all-upgrade: upgrade k4all on it first")
	lab.pod(vipCP)
	lab.reconcile()
	got := lab.bridge(labBridge)
	if s := bridgeNode(got, vipCP); s.Phase != k4allv1alpha1.NetworkPhaseFailed || s.Reason != k4allv1alpha1.NetworkReasonVIPRefused ||
		!strings.Contains(s.Message, "nothing was changed on this node: the node has no k4all-upgrade") {
		t.Errorf("refused: %+v", s)
	}
	if s := bridgeNode(got, vipCP2); s.Reason != k4allv1alpha1.NetworkReasonStoppedByFailure {
		t.Errorf("the next control plane: %+v", s)
	}
	if lab.nncp(vipCP) != nil || lab.nncp(vipCP2) != nil {
		t.Fatal("an address moved")
	}

	lab.now = lab.now.Add(vipRetry + time.Minute)
	lab.reconcile()
	lab.gone()
	delete(lab.says, vipCP)
	// The API server gives a pod its real time of creation.
	lab.now = time.Now()
	lab.reconcile()
	if lab.pod(vipCP) == nil {
		t.Error("the node was not checked again")
	}
}

// A control plane that cannot move the VIP keeps the address of every node
// where it is, also while its bridge waits for Cilium.
func TestNetwork_APIVIPRefusedOnTheLastControlPlane(t *testing.T) {
	lab := newVIPLab(t, haOf(haKubeVIP, "auto"), labNode(vipWorker, false), labNode(vipCP, true), labNode(vipCP2, true))
	b := mainBridge()
	lab.create(&b)
	lab.reconcile()
	lab.say(vipReady, labNIC, labNIC, true, "")
	lab.sayOn(vipCP2, vipRefused, labNIC, labNIC, false, "no unshare")
	lab.reconcile()
	lab.reconcile()
	got := lab.bridge(labBridge)
	for _, node := range []string{vipWorker, vipCP} {
		if lab.nncp(node) != nil {
			t.Errorf("the address of %s moved", node)
		}
		if s := bridgeNode(got, node); s.Reason != k4allv1alpha1.NetworkReasonStoppedByFailure || !strings.Contains(s.Message, "of node vip-cp2: no unshare") {
			t.Errorf("%s: %+v", node, s)
		}
	}
	if s := bridgeNode(got, vipCP2); s.Reason != k4allv1alpha1.NetworkReasonVIPRefused {
		t.Errorf("the node that refuses: %+v", s)
	}
}

// The move a bridge makes once Cilium knows it is checked with the others.
func TestPlan_VIPMoveLater(t *testing.T) {
	node := planNode{name: "a", kind: nodeTypeControl, state: plainNode(), vip: apiVIPOf(haOf(haKubeVIP, "auto")),
		addressWait: func(string) string { return "waits for Cilium" }}
	later := planNetwork([]k4allv1alpha1.NetworkBridge{mainBridge()}, nil, []planNode{node}).nodes["a"]
	if later.vip != nil || later.takes || later.vipLater == nil || later.vipLater.From != labNIC || later.vipLater.To != labBridge || !later.vipLater.Follow {
		t.Errorf("while the bridge waits: %+v, %+v", later.vip, later.vipLater)
	}
	node.addressWait = nil
	now := planNetwork([]k4allv1alpha1.NetworkBridge{mainBridge()}, nil, []planNode{node}).nodes["a"]
	if now.vip == nil || !now.takes || now.vipLater != nil || now.vip.Key == later.vipLater.Key {
		t.Errorf("once it can: %+v, %+v", now.vip, now.vipLater)
	}
}

func parsedVIPReport(t *testing.T, text string) vipReport {
	t.Helper()
	rep := vipReport{}
	if text == "" {
		return rep
	}
	if err := json.Unmarshal([]byte(text), &rep); err != nil {
		t.Fatalf("the report %q: %v", text, err)
	}
	return rep
}

// leaseOf says which node holds the VIP.
func (l *vipLab) leaseOf(holder string) {
	l.t.Helper()
	ctx := context.Background()
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: kubeVIPLease}}
	if _, err := controllerutil.CreateOrUpdate(ctx, l.c, lease, func() error { lease.Spec.HolderIdentity = &holder; return nil }); err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { _ = l.c.Delete(ctx, lease) })
}

// The address of the control plane that holds the VIP moves only once a pod
// gave the VIP to another one: at the node's turn, with all of them checked.
func TestNetwork_TheVIPIsGivenAwayFirst(t *testing.T) {
	lab := newVIPLab(t, haOf(haKubeVIP, "auto"), labNode(vipCP, true), labNode(vipCP2, true))
	lab.leaseOf(vipCP)
	lab.kubeVIP(vipCP2, labNIC, true)
	b := mainBridge()
	lab.create(&b)
	gives := func(node string) bool {
		t.Helper()
		pod := lab.pod(node)
		if pod == nil {
			t.Fatalf("no pod on %s", node)
		}
		given := pod.Labels[vipGivesLabel] != ""
		if script := pod.Spec.Containers[0].Env[0].Value; strings.Contains(script, "\nGIVE=1\n") != given {
			t.Errorf("the pod on %s: labelled %t, and its script is another", node, given)
		}
		return given
	}
	lab.reconcile()
	if gives(vipCP) || gives(vipCP2) {
		t.Fatal("the VIP is given away with a control plane unchecked")
	}
	lab.say(vipReady, labNIC, labNIC, true, "")
	lab.reconcile()
	if gives(vipCP) {
		t.Fatal("the VIP is given away with the other control plane unchecked")
	}
	lab.sayOn(vipCP2, vipReady, labNIC, labNIC, true, "")
	lab.reconcile()
	if lab.nncp(vipCP) != nil || lab.pod(vipCP) != nil {
		t.Fatal("the pod that checked makes place for the one that gives, before the address moves")
	}
	lab.gone()
	delete(lab.says, vipCP)
	lab.reconcile()
	if !gives(vipCP) || gives(vipCP2) {
		t.Fatal("the pod at the node's turn does not give the VIP away, or another one does")
	}
	lab.reconcile()
	if lab.nncp(vipCP) != nil {
		t.Fatal("the address moved before the VIP was given away")
	}
	// Ready, it gave the VIP away, or has it as before: it answers either way.
	// The API server refuses the NNCP for longer than a pod is good for: the
	// next one does not give the VIP away again.
	taken := lab.r.Client
	lab.r.Client = hookedClient{Client: taken, do: func(obj client.Object) error {
		if obj != nil && obj.GetObjectKind().GroupVersionKind() == nncpGVK {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "nncps"}, obj.GetName(), errors.New("a policy says no"))
		}
		return nil
	}}
	refused := func() {
		t.Helper()
		if _, err := lab.r.Reconcile(context.Background(), networkRequest); !apierrors.IsForbidden(err) || lab.nncp(vipCP) != nil {
			t.Fatalf("the refused NNCP: %v", err)
		}
	}
	lab.say(vipReady, labNIC, labNIC, true, "")
	refused()
	lab.now = lab.now.Add(vipReadyFor + time.Minute)
	lab.reconcile()
	if lab.pod(vipCP) != nil {
		t.Fatal("a pod that is too old for the NNCP stays")
	}
	lab.gone()
	delete(lab.says, vipCP)
	lab.now = time.Now() // the API server's, for the new pod
	lab.reconcile()
	if gives(vipCP) {
		t.Fatal("the VIP is given away again for the NNCP that was refused")
	}
	lab.say(vipReady, labNIC, labNIC, true, "")
	refused()
	lab.r.Client = taken
	lab.reconcile()
	if lab.nncp(vipCP) == nil || gives(vipCP) {
		t.Fatal("ready, and the address does not move")
	}
}

// Who gives the VIP away: the node that has it, when another control plane
// can take it now.
func TestNetwork_GivesVIP(t *testing.T) {
	const cp3 = "vip-cp3"
	node := func(name string, controlPlane bool, ready corev1.ConditionStatus) *corev1.Node {
		n := labNode(name, controlPlane)
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}
		return n
	}
	cp, cp2, third := node(vipCP, true, corev1.ConditionTrue), node(vipCP2, true, corev1.ConditionTrue), node(cp3, true, corev1.ConditionTrue)
	away, worker := node(vipCP2, true, corev1.ConditionFalse), node(vipWorker, false, corev1.ConditionTrue)
	giving := map[string]*corev1.Pod{vipCP2: {ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{vipGivesLabel: labelTrue}},
		Spec: corev1.PodSpec{NodeName: vipCP2}, Status: corev1.PodStatus{Phase: corev1.PodPending}}}
	for _, tt := range []struct {
		name    string
		nodes   []*corev1.Node
		holder  string
		runs    map[string]bool
		pods    map[string]*corev1.Pod
		address string
		// iface is ha.interface; moved has its default route on the bridge, and
		// silent has no report of nmstate.
		iface         string
		moved, silent string
		want          bool
	}{
		{name: "another one can take it", nodes: []*corev1.Node{cp, cp2}, holder: vipCP, runs: map[string]bool{vipCP2: true}, want: true},
		{name: "another node has it", nodes: []*corev1.Node{cp, cp2}, holder: vipCP2, runs: map[string]bool{vipCP2: true}},
		{name: "no lease", nodes: []*corev1.Node{cp, cp2}, runs: map[string]bool{vipCP2: true}},
		{name: "one control plane", nodes: []*corev1.Node{cp, worker}, holder: vipCP, runs: map[string]bool{vipCP: true, vipWorker: true}},
		{name: "the other one is not ready", nodes: []*corev1.Node{cp, away}, holder: vipCP, runs: map[string]bool{vipCP2: true}},
		{name: "the other one runs no kube-vip", nodes: []*corev1.Node{cp, cp2}, holder: vipCP},
		{name: "its kube-vip is not ready", nodes: []*corev1.Node{cp, cp2}, holder: vipCP, runs: map[string]bool{vipCP2: false}},
		{name: "the other one gives it away itself", nodes: []*corev1.Node{cp, cp2}, holder: vipCP, runs: map[string]bool{vipCP2: true}, pods: giving},
		{name: "a third one can", nodes: []*corev1.Node{cp, cp2, third}, holder: vipCP, runs: map[string]bool{vipCP2: true, cp3: true}, pods: giving, want: true},
		{name: "a VIP that is a name", nodes: []*corev1.Node{cp, cp2}, holder: vipCP, runs: map[string]bool{vipCP2: true}, address: "api.example.com"},
		{name: "its kube-vip is not where its address is", nodes: []*corev1.Node{cp, cp2}, holder: vipCP, runs: map[string]bool{vipCP2: true}, moved: vipCP2},
		{name: "nothing tells where its address is", nodes: []*corev1.Node{cp, cp2}, holder: vipCP, runs: map[string]bool{vipCP2: true}, silent: vipCP2},
		{name: "ha.interface is set by hand", nodes: []*corev1.Node{cp, cp2}, holder: vipCP, runs: map[string]bool{vipCP2: true}, iface: labNIC, moved: vipCP2, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{}
			if tt.holder != "" {
				objects = append(objects, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: kubeVIPLease},
					Spec: coordinationv1.LeaseSpec{HolderIdentity: &tt.holder}})
			}
			for node, ready := range tt.runs {
				status := corev1.ConditionFalse
				if ready {
					status = corev1.ConditionTrue
				}
				objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: kubeVIPPod(node)},
					Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "kube-vip", Env: []corev1.EnvVar{{Name: "vip_interface", Value: labNIC}}}}},
					Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}}})
			}
			c := fake.NewClientBuilder().WithObjects(objects...).Build()
			ha := haOf(haKubeVIP, cmp.Or(tt.iface, "auto"))
			if tt.address != "" {
				ha.ApiControlEndpoint = tt.address
			}
			w := &networkWorld{vip: apiVIPOf(ha), vipPods: tt.pods, states: map[string]*networkState{}}
			for _, n := range tt.nodes {
				w.nodes = append(w.nodes, *n)
				switch n.Name {
				case tt.silent:
				case tt.moved:
					w.states[n.Name] = &networkState{current: currentState(nil, []interface{}{defaultRoute(labBridge, "192.0.2.1")}, nil, nil)}
				default:
					w.states[n.Name] = plainNode()
				}
			}
			r := &NetworkReconciler{Client: c, APIReader: c, Runner: &NodeRunner{Client: c}}
			if got, err := r.givesVIP(context.Background(), w, vipCP); err != nil || got != tt.want {
				t.Errorf("%t, %v", got, err)
			}
		})
	}
}
