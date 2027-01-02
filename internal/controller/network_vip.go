package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// The API VIP, when a bridge takes a control plane's main address or gives
// it back.
//
// On an HA cluster each control plane announces the API VIP on one named
// interface: vip_interface of kube-vip's static pod. The node's address
// moves to another interface, the VIP does not follow, and the old one is a
// bridge's port without addresses (or a bridge that is gone): the kube-vip
// there keeps its lease through its own API server, and the VIP answers
// nowhere.
//
// kube-vip's manifest belongs to the host (k4all ADR-0007), so the host's
// own tool writes it: `k4all-upgrade kube-vip-manifest --write`, which puts
// the VIP on the interface of the default route when ha.interface is auto.
// The operator runs it on the node with the NodeRunner, and starts that pod
// BEFORE the address moves: the kubelet of a control plane talks to the API
// server through the VIP, and once the VIP is gone it may start no pod
// (kubeadm's controlPlaneEndpoint is the VIP). The script (vipBody) checks
// that the tool can do it, also with no API server to ask, and that the VIP
// answers, says it is ready, and only then the NNCP is written. From there
// on the script needs nothing of the cluster: it runs the tool whenever the
// default route moves between the two interfaces, in either direction, so
// also when nmstate takes a node back.
//
// The node's step ends when the VIP is announced on the interface that has
// the address and answers from the node, and kube-vip runs again there with
// its new manifest: until then another control plane answers for the VIP, and
// the next one must not go. What still has to follow is on the
// node's NNCP (networkVIPAnnotation), so a new operator goes on with it.
//
// The node that holds the VIP gives it to another control plane first: with
// the interface its kube-vip names gone, the lease would only run out, and
// the VIP be away for up to 25 seconds. At the node's turn, with all else
// ready, a pod that gives (vipGivesLabel) takes the place of the one that
// checked: it moves kube-vip's manifest out of the kubelet's directory, and
// kube-vip gives its lease up as it stops. Once the VIP answers on another
// node, or after GIVE_SECONDS, the manifest goes back as it was, all of that
// BEFORE the NNCP is written: kube-vip is there again, without the lease,
// whatever becomes of the network, of the pod or of the operator. Only then
// the pod is ready; when no other node took the VIP, only once it answers
// again, and without that in BACK_SECONDS the network does not change. It
// needs nothing of the API server for it. A manifest that a killed pod or a
// reboot leaves aside is put back by k4all-upgrade on the node, whose file
// and lock these are (Upgrader.give_api_address does the same before a
// reboot): its agent looks every minute. A node whose k4all-upgrade does not
// know the file yet keeps the VIP and its lease, and so does one with nobody
// to take it (givesVIP).
//
// The tool reads ha.* from the ClusterConfig, and from the node's
// /etc/k4all-config.yaml when the API does not answer. On a control plane
// that joined, that file knows of no HA (the installer asks for it on the
// bootstrap node only), so the tool would leave the VIP where it is just
// when it matters. The script therefore runs the tool in a mount namespace
// of its own, where that file has the ClusterConfig's settings: nothing is
// written on the host but kube-vip's manifest, by the tool itself.
//
// Before a node's address moves, a worker's too, and before its Cilium agent
// is restarted for that, every ready control plane whose address is to move is checked in the same way (checkAllVIPs),
// also one whose bridge still waits for Cilium: a node that cannot do it
// keeps the addresses of all nodes where they are, and the cluster is not
// left with half of its nodes moved. A control plane that is not ready
// cannot be asked: it is checked at its own turn, as all of them are again.
//
// Nothing moves the VIP of a kube-vip whose ha.interface is set by hand:
// there a bridge cannot take the address (vipRefuses), and it gives the
// address back only to the interface that announces the VIP already (the
// script's check). Where a ClusterConfig still says keepalived, which k4all
// no longer supports (haKeepalived), no control plane's address moves.

const (
	// networkVIPAnnotation on a control plane's NNCP is the move the API VIP
	// has still to follow (vipMove, JSON).
	networkVIPAnnotation = "network.k4all.magesgate.com/api-vip"
	// vipLabel on a runner pod names the move it follows (vipMove.Key).
	vipLabel = "network.k4all.magesgate.com/api-vip"
	// vipGivesLabel on a runner pod: it gives the VIP to another control
	// plane before it is ready.
	vipGivesLabel = "network.k4all.magesgate.com/api-vip-gives"
	// kubeVIPLease is kube-vip's lease in kube-system: the node it names
	// holds the VIP.
	kubeVIPLease = "plndr-cp-lock"

	haKubeVIP = "kubevip"
	// kubeVIPClass is the class of the LoadBalancer Services kube-vip
	// announces.
	kubeVIPClass = "kube-vip.io/kube-vip-class"

	// vipPodDeadline is how long the pod may run, in seconds: well above
	// networkApplyTimeout.
	vipPodDeadline = 1500
	// vipReadyTimeout: a pod that has not said it is ready by then cannot
	// follow the VIP.
	vipReadyTimeout = 3 * time.Minute
	// vipReadyFor is how old a ready pod may be when the NNCP is written: it
	// must outlive nmstate's apply.
	vipReadyFor = 5 * time.Minute
	// vipRetry is how long a node that cannot move the VIP is left before it
	// is checked again.
	vipRetry = 10 * time.Minute
	vipPoll  = 3 * time.Second
)

const (
	vipPreparesMessage = "checks that the API VIP can follow the node's address, before the address moves"
	// vipPreparesAllMessage is said of a node whose address is to move,
	// while the control planes after it are checked.
	vipPreparesAllMessage = "checks that the API VIP can follow the address of every control plane that is still to move, " +
		"before this node's address does"
	// vipPreparesRestartMessage is the same, when the node's Cilium agent is
	// to be restarted first.
	vipPreparesRestartMessage = "checks that the API VIP can follow the address of every control plane that is still to move, " +
		"before this node's Cilium agent restarts and its address moves"
	vipFollowsMessage = "the node's address moved; the API VIP follows it"
	// kubeVIPStartsMessage is said once the VIP answers, while the node's own
	// kube-vip is not back: the VIP may be another control plane's.
	kubeVIPStartsMessage = "the node's address moved and the API VIP answers; kube-vip starts again on this node"
	// kubeVIPNotBackMessage: the same, for too long.
	kubeVIPNotBackMessage = "the node's address is on %s and the API VIP answers, but kube-vip does not run again on this node after %s: " +
		"see why with `kubectl -n kube-system describe pod %s`; the rollout stopped here, and goes on once it runs"
	vipRefusedPrefix   = "the API VIP cannot follow the node's address, so nothing was changed on this node: "
	vipNotMovedMessage = "the node's address is on %s, and the API VIP has not followed it in %s (%s): run " +
		"`k4all-upgrade kube-vip-manifest --write` on the node (while the API server does not answer, it needs the " +
		"ClusterConfig's spec.cluster.ha in the node's /etc/k4all-config.yaml); the rollout stopped here"
	// vipKeepsTrying is said of a refusal: the node is checked again.
	vipKeepsTrying = "; it is checked again every few minutes"
)

// apiVIP is how the cluster's control planes announce the API VIP.
type apiVIP struct {
	// kind is haKubeVIP, or haKeepalived, which is refused.
	kind string
	// iface is ha.interface when it is set by hand; "" for auto.
	iface string
	// address is ha.apiControlEndpoint.
	address string
	// announced are the addresses kube-vip puts on a node's
	// interface while it holds them: the VIP and kube-vip's Services.
	announced map[netip.Addr]bool
}

// apiVIPOf is the API VIP of a ClusterConfig, nil without one.
func apiVIPOf(ha k4allv1alpha1.HAConfig) *apiVIP {
	if ha.Type != haKeepalived && (ha.Type != haKubeVIP || ha.ApiControlEndpoint == "") {
		// The host writes no kube-vip without an apiControlEndpoint either.
		return nil
	}
	v := &apiVIP{kind: ha.Type, iface: ha.Interface, address: ha.ApiControlEndpoint, announced: map[netip.Addr]bool{}}
	if v.iface == "auto" {
		v.iface = ""
	}
	v.announce(v.address)
	return v
}

func (v *apiVIP) announce(address string) {
	if addr, err := netip.ParseAddr(address); err == nil {
		v.announced[addr] = true
	}
}

// follows: the host's tool moves the VIP to the default route's interface.
func (v *apiVIP) follows() bool { return v.kind == haKubeVIP && v.iface == "" }

// readAPIVIP adds what kube-vip announces next to the VIP: the addresses of
// the LoadBalancer Services of its class.
func (r *NetworkReconciler) readAPIVIP(ctx context.Context, config *k4allv1alpha1.ClusterConfig) (*apiVIP, error) {
	if config == nil {
		return nil, nil
	}
	v := apiVIPOf(config.Spec.Cluster.HA)
	if v == nil || v.kind != haKubeVIP {
		return v, nil
	}
	services := &corev1.ServiceList{}
	if err := r.reader().List(ctx, services); err != nil {
		return nil, fmt.Errorf("list Services: %w", err)
	}
	for _, s := range services.Items {
		if s.Spec.LoadBalancerClass == nil || *s.Spec.LoadBalancerClass != kubeVIPClass {
			continue
		}
		for _, ingress := range s.Status.LoadBalancer.Ingress {
			v.announce(ingress.IP)
		}
	}
	return v, nil
}

// withoutAnnounced takes the announced addresses out of a node's state:
// they are on the interface of the node that holds them now, and are not
// the node's. A bridge that took them over with the node's static addresses
// would keep them for ever, also when another node announces them. An
// address that is the only one of its interface stays: whatever it is, the
// node has no other there.
func (s *networkState) withoutAnnounced(v *apiVIP) {
	if v == nil {
		return
	}
	// Not interfaces(), which copies.
	list, _ := s.current["interfaces"].([]interface{})
	for _, i := range list {
		iface, _ := i.(map[string]interface{})
		for _, family := range []string{"ipv4", "ipv6"} {
			ip, _ := iface[family].(map[string]interface{})
			list, _ := ip["address"].([]interface{})
			own := []interface{}{}
			global := false
			for _, a := range list {
				addr, _ := a.(map[string]interface{})
				parsed, err := netip.ParseAddr(str(addr, "ip"))
				if err == nil && v.announced[parsed] {
					continue
				}
				own = append(own, a)
				global = global || (err == nil && !parsed.IsLinkLocalUnicast())
			}
			if len(own) < len(list) && (global || dynamic(iface)) {
				ip["address"] = own
			}
		}
	}
}

// vipRefuses says why a bridge with intent cannot be on this control plane
// for the sake of the API VIP, "" when it can. source is where the bridge
// takes the node's addresses from, current the uplink it has already: what
// a node has already is not refused.
func (r *nodeRender) vipRefuses(intent *bridgeIntent, source string, current []string) string {
	const instead = "use another NIC as the uplink, or leave the control planes out with the nodeSelector"
	v := r.vip
	if v == nil || source == intent.Name {
		return ""
	}
	takes := source != ""
	switch {
	case takes && v.kind == haKeepalived:
		return keepalivedUnsupported + "; until then a bridge cannot take the address of a control plane here; " + instead
	case takes && v.host() == "":
		return fmt.Sprintf("ha.apiControlEndpoint %q is not an address, so nothing could tell whether the API VIP follows the "+
			"node's address: a bridge cannot take the address of a control plane here; %s", v.address, instead)
	case v.follows():
		return ""
	case takes:
		return fmt.Sprintf("ha.interface of the ClusterConfig keeps the API VIP on %s, so it would not follow the node's "+
			"address: a bridge cannot take the address of a control plane here; set ha.interface to auto in the "+
			"ClusterConfig, or %s", v.iface, instead)
	case v.iface != "" && !slices.Contains(current, v.iface) && (slices.Contains(intent.nics(), v.iface) || intent.Port == v.iface):
		return fmt.Sprintf("%s announces the API VIP (ha.interface of the ClusterConfig), and an uplink has no addresses: %s",
			v.iface, instead)
	}
	return ""
}

// vipMove is a move of a control plane's main address that the API VIP must
// follow.
type vipMove struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Follow: the host's tool moves the VIP. Otherwise it is announced on To
	// already, and is only checked.
	Follow bool `json:"follow"`
	// Key names the move and the plan it is part of.
	Key string `json:"key"`
}

// vipMoveOf is the move of the plan that concerns the API VIP: of the
// default route's interface, or of ha.interface. nil when there is none.
func (r *nodeRender) vipMoveOf(p *nodePlan) *vipMove {
	if r.vip == nil {
		return nil
	}
	moves := map[string]string{}
	for _, b := range p.intent.Bridges {
		if source := r.sources[b.Name]; source != "" && source != b.Name {
			moves[source] = b.Name
		}
	}
	for bridge, uplink := range r.given {
		moves[bridge] = uplink
	}
	if len(moves) == 0 {
		return nil
	}
	from := r.state.defaultRouteInterface()
	if moves[r.vip.iface] != "" {
		from = r.vip.iface
	}
	if from == "" {
		// nmstate reports no default route: any address that moves may be it.
		from = sortedKeys(moves)[0]
	}
	to := moves[from]
	if to == "" {
		return nil
	}
	m := &vipMove{From: from, To: to, Follow: r.vip.follows()}
	m.Key = hashHex([]byte(fmt.Sprintf("%s|%s|%s|%t|%s", p.hash, from, to, m.Follow, r.vip.address)), 16)
	return m
}

// vipMoveLater is the move of a bridge that will take the node's addresses
// from source, once the CNI knows it; nil when it does not concern the VIP.
// The plan that makes it is not there yet, so its key names the move alone.
func (r *nodeRender) vipMoveLater(source, bridge string) *vipMove {
	if r.vip == nil {
		return nil
	}
	if from := r.state.defaultRouteInterface(); from != "" && from != source {
		return nil
	}
	m := &vipMove{From: source, To: bridge, Follow: r.vip.follows()}
	m.Key = hashHex([]byte(fmt.Sprintf("later|%s|%s|%t|%s", source, bridge, m.Follow, r.vip.address)), 16)
	return m
}

// vipReport is the JSON the script prints whenever something changes.
type vipReport struct {
	// State is ready or refused.
	State string `json:"state"`
	// Default is the interface of the node's default route, Interface the
	// one that announces the VIP.
	Default   string `json:"default"`
	Interface string `json:"interface"`
	// Answers: the VIP answered from the node three times in a row since
	// one of them changed.
	Answers bool `json:"answers"`
	// Why says why it is refused, or what the host's tool said last.
	Why string `json:"why"`
	// Gave says whether a pod that gives the VIP away did, and why not.
	Gave string `json:"gave"`
}

const (
	vipReady   = "ready"
	vipRefused = "refused"
)

// followed tells whether the VIP is where the node's address is, on
// expected.
func (rep vipReport) followed(m *vipMove, expected string) bool {
	return rep.State == vipReady && rep.Default == expected && rep.Answers && (!m.Follow || rep.Interface == expected)
}

// text is the report for a message.
func (rep vipReport) text() string {
	switch {
	case rep.State == "":
		return "nothing on the node says where it is"
	case rep.Why != "":
		return rep.Why
	case !rep.Answers:
		return fmt.Sprintf("it is announced on %s and does not answer", rep.Interface)
	}
	return "it is announced on " + rep.Interface
}

var vipHostPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// vipScript follows a move on its node. resume: the address has moved
// already, and there is nothing to check first. gives: another control plane
// gets the VIP before the script is ready.
func vipScript(v *apiVIP, m *vipMove, resume, gives bool) string {
	unsupported := ""
	if v.kind == haKeepalived {
		unsupported = keepalivedUnsupported
	}
	vars := "UNSUPPORTED=" + shQuote(unsupported) + "\nVIP=" + shQuote(v.host()) + "\nFROM=" + shQuote(m.From) + "\nTO=" + shQuote(m.To) +
		"\nADDRESS=" + shQuote(strings.Trim(v.host(), "[]")) + fmt.Sprintf("\nFOLLOW=%d\nRESUME=%d\nGIVE=%d\n", boolInt(m.Follow), boolInt(resume), boolInt(gives))
	return vars + "MARK=" + shQuote(runnerResultMarker) + "\n" + vipBody
}

// host is the VIP as a URL has it, "" when ha.apiControlEndpoint is no
// address and no name.
func (v *apiVIP) host() string {
	if addr, err := netip.ParseAddr(v.address); err == nil {
		if addr.Is6() {
			return "[" + v.address + "]"
		}
		return v.address
	}
	if vipHostPattern.MatchString(v.address) {
		return v.address
	}
	return ""
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// vipBody is the script after its variables. POSIX sh, with the node's own
// tools; what it relies on is the host's of v2.2.4 and later:
//   - `k4all-upgrade kube-vip-manifest` prints the manifest this node should
//     have, with --write it writes it; vip_interface is the default route's
//     when ha.interface is auto. It exits 0 also when it writes nothing, so
//     the manifest is read, not its exit code.
//   - it reads ha.* from the ClusterConfig, and when the API does not
//     answer (the VIP is gone) from /etc/k4all-config.yaml, of which it reads
//     nothing else here; it asks the API with /etc/kubernetes/admin.conf.
//
// And of v2.8.6 and later, else the VIP is not given away: k4all-upgrade puts
// ASIDE back in its place, each minute and after a boot, while it has LOCK. A
// manifest that is there by then stays, here too.
const vipBody = `set -u
export LC_ALL=C
export PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:${PATH:-}"
TOOL=/usr/local/bin/k4all-upgrade
MANIFEST=/etc/kubernetes/manifests/kube-vip.yaml
CONFIG=/etc/k4all-config.yaml
ADMIN=/etc/kubernetes/admin.conf
SCRATCH=/tmp
ASIDE=/etc/kubernetes/kube-vip.yaml.k4all-aside
LOCK=/var/lib/k4all/upgrade/lock
GIVE_SECONDS=15
BACK_SECONDS=45
last=""
gave=""

clean() { printf '%s' "$1" | tr -d '"\\' | tr '\n\t' '  ' | cut -c 1-400; }

# say STATE DEFAULT INTERFACE ANSWERS WHY, when it is not what was said last
say() {
	line=$(printf '{"state":"%s","default":"%s","interface":"%s","answers":%s,"why":"%s","gave":"%s"}' \
		"$1" "$(clean "$2")" "$(clean "$3")" "$4" "$(clean "$5")" "$(clean "$gave")")
	[ "$line" = "$last" ] || printf '%s%s\n' "$MARK" "$line"
	last="$line"
}

refuse() {
	say refused "$(route)" "$(held)" false "$1"
	exit 0
}

# An API server that is ready answers on the VIP, as the host's tool wants it.
serves() { curl -skf -o /dev/null --max-time 3 "https://$VIP:6443/readyz"; }

# The interface of the default route, as the host's tool takes it.
route() { ip -o route show default 2>/dev/null | sed -n 's/.*[[:space:]]dev[[:space:]][[:space:]]*\([^[:space:]]*\).*/\1/p' | head -n 1; }

vip_interface() { yq e '.spec.containers[].env[] | select(.name == "vip_interface") | .value' - 2>/dev/null | head -n 1; }

# The interface that announces the VIP.
held() { vip_interface <"$MANIFEST" 2>/dev/null; }

# The VIP is within reach: also with an API server behind it that is not well,
# which is not the network's. Without an address to ask, nothing can tell.
answers() { [ -z "$VIP" ] || curl -sk -o /dev/null --max-time 3 "https://$VIP:6443/healthz"; }

# with_ha HOW ARGS...: the host's tool, where $CONFIG has the ha settings of
# the ClusterConfig. The mounts are in a namespace of this one run (unshare
# makes them private): the host's files stay as they are, and nothing is
# left, whatever ends the run. HOW offline: also without an API server, for
# a rehearsal; never to write.
with_ha() {
	unshare -m /bin/sh -c '
umask 077
how=$1 config=$2 admin=$3 scratch=$4 address=$5
shift 5
mount -t tmpfs tmpfs "$scratch" || exit 1
printf "spec:\n  cluster:\n    ha:\n      type: kubevip\n      interface: auto\n      apiControlEndpoint: \"%s\"\n" "$address" >"$scratch/config" &&
	mount --bind "$scratch/config" "$config" || exit 1
if [ "$how" = offline ]; then
	printf "apiVersion: v1\nkind: Config\nclusters:\n- name: none\n  cluster: {server: \"https://127.0.0.1:1\"}\ncontexts:\n- name: none\n  context: {cluster: none}\ncurrent-context: none\n" >"$scratch/admin" &&
		mount --bind "$scratch/admin" "$admin" || exit 1
fi
umask 022
exec "$@"' sh "$1" "$CONFIG" "$ADMIN" "$SCRATCH" "$ADDRESS" "$TOOL" kube-vip-manifest ${2:+"$2"}
}

# The tool must put the VIP on the interface of the default route: asked now,
# and when the API server does not answer.
rehearse() {
	want=$(with_ha "$1" 2>/dev/null) ||
		refuse "k4all-upgrade kube-vip-manifest fails on the node$2: $(with_ha "$1" 2>&1 >/dev/null | tail -n 1)"
	want=$(printf '%s\n' "$want" | vip_interface)
	[ "$want" = "$dev" ] || refuse "k4all-upgrade kube-vip-manifest on the node$2 says ${want:-no interface} for the VIP, and not $dev"
}

preflight() {
	[ -z "$UNSUPPORTED" ] || refuse "$UNSUPPORTED"
	dev=$(route)
	[ "$dev" = "$FROM" ] || refuse "the node's default route goes through ${dev:-no interface}, and not through $FROM"
	command -v curl >/dev/null 2>&1 || refuse "the node has no curl to tell whether the VIP answers"
	command -v yq >/dev/null 2>&1 || refuse "the node has no yq to read kube-vip's manifest"
	now=$(held)
	[ -n "$now" ] || [ ! -e "$ASIDE" ] || refuse "an upgrade of k4all is at work on the node, and has kube-vip's manifest aside until the VIP is on another node"
	[ -f "$MANIFEST" ] || refuse "the node has no $MANIFEST: run k4all-upgrade kube-vip-manifest --write on it"
	if [ "$FOLLOW" = 1 ]; then
		[ -x "$TOOL" ] || refuse "the node has no k4all-upgrade: upgrade k4all on it first"
		command -v unshare >/dev/null 2>&1 || refuse "the node has no unshare to run k4all-upgrade with the settings of the ClusterConfig"
		rehearse online ""
		rehearse offline ", with no API server to ask,"
		[ "$now" = "$FROM" ] || [ "$now" = "$TO" ] ||
			refuse "kube-vip announces the VIP on ${now:-no interface}, and not on $FROM: run k4all-upgrade kube-vip-manifest --write on the node"
	else
		[ "$now" = "$TO" ] || refuse "kube-vip announces the VIP on ${now:-no interface}, and the address goes to $TO: set ha.interface to auto in the ClusterConfig"
	fi
	# Announced where the address goes, it answers only once that is there.
	[ "$now" = "$FROM" ] || return 0
	tries=0
	until answers; do
		tries=$((tries + 1))
		[ "$tries" -ge 3 ] && refuse "the VIP does not answer from the node already"
		sleep 2
	done
}

# No hop and no pass of the agent is at work on the node, until fd 9 closes.
alone() {
	command -v flock >/dev/null 2>&1 || return 1
	(: >>"$LOCK") 2>/dev/null || return 1
	exec 9>>"$LOCK"
	flock -w 20 9 && return 0
	exec 9>&-
	return 1
}

# kube-vip's manifest back in its place; one written there meanwhile stays.
put_back() {
	out=$(mv -n "$ASIDE" "$MANIFEST" 2>&1)
	[ -e "$MANIFEST" ] || refuse "kube-vip is off on the node, its manifest does not go back: move $ASIDE to $MANIFEST there ($out)"
	rm -f "$ASIDE"
}

# Another node has the VIP: it is on no interface here, and answers.
elsewhere() { here=$(ip -o addr show to "$ADDRESS" 2>/dev/null) && [ -z "$here" ] && serves; }

# No other node took the VIP: it is on none until a kube-vip has it again,
# this node's or another one's.
comes_back() {
	end=$(($(uptime_seconds) + BACK_SECONDS))
	until serves; do
		[ "$(uptime_seconds)" -lt "$end" ] ||
			refuse "this node gave the API address up, and for $BACK_SECONDS s it has been on no node since: look at kube-vip on the node that holds the lease plndr-cp-lock in kube-system"
		sleep 0.5
	done
}

uptime_seconds() { cut -d. -f1 /proc/uptime; }

# This node's kube-vip gives its lease up, for another one to take the VIP.
# Not in a subshell: the pod's TERM must find the traps.
give() {
	if ! grep -qF "$ASIDE" "$TOOL" || ! systemctl -q is-active k4all-upgrade-agent.timer; then
		gave="no: k4all-upgrade on the node would not put the manifest back if this pod were killed"
		return
	fi
	if ! alone; then
		gave="no: k4all-upgrade is at work on the node"
		return
	fi
	if elsewhere; then
		gave="no: another node has it already"
	else
		trap put_back EXIT
		trap 'put_back; exit 143' TERM INT HUP
		end=$(($(uptime_seconds) + GIVE_SECONDS))
		gave="another node has it now"
		mv "$MANIFEST" "$ASIDE"
		until elsewhere; do
			if [ "$(uptime_seconds)" -ge "$end" ]; then
				gave="no: it answered on no other node in $GIVE_SECONDS s"
				break
			fi
			sleep 0.5
		done
		put_back
		trap - EXIT TERM INT HUP
		case "$gave" in no:*) comes_back ;; esac
	fi
	exec 9>&-
}

# Left aside by a pod that was killed. A hop's has the lock.
if [ -e "$ASIDE" ] && alone; then
	put_back
	exec 9>&-
fi
[ "$RESUME" = 1 ] || preflight
[ "$GIVE" = 0 ] || give

key=""
good=0
why=""
while :; do
	dev=$(route)
	now=$(held)
	# Aside, the manifest is a hop's: it goes back by itself, as it was.
	if [ "$FOLLOW" = 1 ] && [ ! -e "$ASIDE" ] && [ "$dev" != "$now" ] && { [ "$dev" = "$FROM" ] || [ "$dev" = "$TO" ]; }; then
		say ready "$dev" "$now" false "$why"
		why=""
		out=$(with_ha online --write 2>&1) || out=$("$TOOL" kube-vip-manifest --write 2>&1) || why="k4all-upgrade kube-vip-manifest: $(printf '%s\n' "$out" | tail -n 1)"
		now=$(held)
	fi
	if [ "$dev/$now" != "$key" ]; then
		key="$dev/$now"
		good=0
	fi
	if answers; then good=$((good + 1)); else good=0; fi
	if [ "$good" -ge 3 ]; then ok=true; else ok=false; fi
	say ready "$dev" "$now" "$ok" "$why"
	sleep 2
done
`

func vipPodName(node string) string { return shortName("k4all-api-vip-" + node) }

// vipState is what the operator knows of the VIP of a control plane.
type vipState struct {
	// pending: nmstate moved the address (or took it back), and the VIP has
	// not followed; says is where it is.
	pending bool
	says    string
	to      string
	// kubeVIP names the node's kube-vip pod, when all that is missing is that
	// it runs again.
	kubeVIP string
	// refused says why the VIP cannot follow the move the plan asks for, or
	// will ask for (nodePlan.vipLater, later); nothing was changed on the
	// node.
	refused string
	later   bool
}

// readVIPPods reads the pods that follow the VIP, by node.
func (r *NetworkReconciler) readVIPPods(ctx context.Context, w *networkWorld) error {
	w.vipPods = map[string]*corev1.Pod{}
	if r.Runner == nil {
		return nil
	}
	pods := &corev1.PodList{}
	if err := r.reader().List(ctx, pods, client.InNamespace(r.Runner.Namespace), client.HasLabels{vipLabel}); err != nil {
		return fmt.Errorf("list the pods that follow the API VIP: %w", err)
	}
	for i := range pods.Items {
		w.vipPods[pods.Items[i].Spec.NodeName] = &pods.Items[i]
	}
	return nil
}

// followVIP reads how the VIP of each node goes, ends what is over, and
// keeps a pod at work where the VIP has still to follow.
func (r *NetworkReconciler) followVIP(ctx context.Context, w *networkWorld, plan networkPlan) (map[string]vipState, error) {
	out := map[string]vipState{}
	kept := map[string]bool{}
	taking := addressesToTake(w, plan)
	for i := range w.nodes {
		node := &w.nodes[i]
		nncp, pod := w.nncps[node.Name], w.vipPods[node.Name]
		if nncp != nil && nncp.vip != nil {
			state, keep, err := r.pendingVIP(ctx, w, plan, node, nncp, pod)
			if err != nil {
				return nil, err
			}
			if state.pending {
				out[node.Name] = state
			}
			if keep {
				kept[node.Name] = true
				continue
			}
		}
		if pod == nil || pod.DeletionTimestamp != nil || r.now().Sub(pod.CreationTimestamp.Time) >= vipRetry {
			continue
		}
		move, later := plan.nodes[node.Name].nextMove(nncp)
		if move != nil && move.Key == pod.Labels[vipLabel] && (!later || taking) {
			kept[node.Name] = true
			state := out[node.Name]
			state.refused, state.later = r.refusal(ctx, pod), later
			out[node.Name] = state
		}
	}
	for node, pod := range w.vipPods {
		if !kept[node] {
			if err := r.endVIPPod(ctx, w, pod); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// nextMove is the move the VIP of a node is to follow and that is not
// written yet: the plan's, or (later) the one it makes once the CNI knows
// the bridge.
func (p *nodePlan) nextMove(nncp *nodeNNCP) (move *vipMove, later bool) {
	switch {
	case p == nil:
		return nil, false
	case p.vip != nil && (nncp == nil || nncp.hash != p.hash):
		return p.vip, false
	case p.vip == nil && p.vipLater != nil:
		return p.vipLater, true
	}
	return nil, false
}

// addressesToTake tells whether a node that is ready waits for its turn to
// give its addresses to a bridge, or to have its Cilium agent restarted by
// k4all for that.
func addressesToTake(w *networkWorld, plan networkPlan) bool {
	return slices.ContainsFunc(w.nodes, func(n corev1.Node) bool {
		p, nncp := plan.nodes[n.Name], w.nncps[n.Name]
		if p == nil || !nodeReady(&n) {
			return false
		}
		step := w.ciliumWaitOf(p, n.Name).Step
		return step == hooks.CiliumToRestart || step == hooks.CiliumRestarting || (p.takes && (nncp == nil || nncp.hash != p.hash))
	})
}

// checkAllVIPs asks every ready control plane whose address a bridge is to
// take, but the one whose turn it is ("" for none), whether the VIP can
// follow it. ready: all of them can. One that cannot is in followVIP's answer.
func (r *NetworkReconciler) checkAllVIPs(ctx context.Context, w *networkWorld, plan networkPlan, turn string) (ready bool, err error) {
	ready = true
	for i := range w.nodes {
		node := &w.nodes[i]
		p := plan.nodes[node.Name]
		move, later := p.nextMove(w.nncps[node.Name])
		if node.Name == turn || move == nil || !nodeReady(node) || (!later && !p.takes) {
			continue
		}
		pod := w.vipPods[node.Name]
		switch {
		case pod == nil:
			ready, err = false, r.startVIPPod(ctx, w, node, move, false, false)
		case pod.Labels[vipLabel] != move.Key:
			ready, err = false, r.endVIPPod(ctx, w, pod)
		case pod.DeletionTimestamp != nil:
			ready = false
		default:
			report, out := r.vipReport(ctx, pod)
			ready = ready && !out.ended && report.State == vipReady
		}
		if err != nil {
			return false, err
		}
	}
	return ready, nil
}

// pendingVIP is the state of a move whose NNCP is written. keep: the pod on
// the node stays.
func (r *NetworkReconciler) pendingVIP(ctx context.Context, w *networkWorld, plan networkPlan, node *corev1.Node, nncp *nodeNNCP,
	pod *corev1.Pod) (state vipState, keep bool, err error) {
	move := nncp.vip
	// The rollout no longer waits for this NNCP, and the next one moves the
	// address too: it brings its own pod (armVIP), and none is started here.
	p := plan.nodes[node.Name]
	superseded := p != nil && p.vip != nil && p.hash != nncp.hash && r.now().Sub(nncp.writtenAt) > networkApplyTimeout
	keep = !superseded || (pod != nil && pod.Labels[vipLabel] != p.vip.Key)
	if w.vip == nil {
		// The cluster has no VIP any more.
		return state, false, r.vipFollowed(ctx, nncp)
	}
	expected := move.To
	switch nncp.state {
	case nncpAvailable:
	case nncpFailing:
		expected = move.From // nmstate took the node back
	default:
		return state, keep, r.keepVIPPod(ctx, w, node, move, pod, superseded)
	}
	report := vipReport{}
	if pod != nil && pod.Labels[vipLabel] == move.Key {
		report, _ = r.vipReport(ctx, pod)
	}
	followed := report.followed(move, expected)
	runs := true
	if followed && move.Follow {
		if runs, err = r.kubeVIPRuns(ctx, node.Name, expected); err != nil {
			return state, keep, err
		}
	}
	if followed && runs {
		logf.FromContext(ctx).Info("the API VIP is where the node's address is", "node", node.Name, "interface", report.Interface)
		return state, false, r.vipFollowed(ctx, nncp)
	}
	state = vipState{pending: true, says: report.text(), to: expected}
	if followed {
		state.kubeVIP = kubeVIPPod(node.Name)
	}
	return state, keep, r.keepVIPPod(ctx, w, node, move, pod, superseded)
}

// kubeVIPPod is the name of kube-vip's static pod on a node.
func kubeVIPPod(node string) string { return "kube-vip-" + node }

// kubeVIPRuns tells whether kube-vip runs on a node with the manifest that has
// the VIP on iface. The kubelet deletes the static pod's object and makes it
// again when the manifest changes, so one of before may still be there, or
// none.
func (r *NetworkReconciler) kubeVIPRuns(ctx context.Context, node, iface string) (bool, error) {
	pod := &corev1.Pod{}
	err := r.reader().Get(ctx, types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: kubeVIPPod(node)}, pod)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the kube-vip pod of node %s: %w", node, err)
	}
	onIface := slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool {
		return slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == "vip_interface" && e.Value == iface })
	})
	ready := slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
	return onIface && pod.DeletionTimestamp == nil && ready, nil
}

// keepVIPPod starts the pod of a move again when it is gone or over.
func (r *NetworkReconciler) keepVIPPod(ctx context.Context, w *networkWorld, node *corev1.Node, move *vipMove, pod *corev1.Pod, superseded bool) error {
	switch {
	case superseded || !nodeReady(node):
		return nil
	case pod == nil:
		return r.startVIPPod(ctx, w, node, move, true, false)
	case pod.DeletionTimestamp == nil && (pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed):
		return r.endVIPPod(ctx, w, pod)
	}
	return nil
}

// vipFollowed forgets a move the VIP followed.
func (r *NetworkReconciler) vipFollowed(ctx context.Context, nncp *nodeNNCP) error {
	patch, _ := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
		"annotations": map[string]interface{}{networkVIPAnnotation: nil}}})
	if err := r.Patch(ctx, nncp.obj, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("record on the NNCP %s that the API VIP followed: %w", nncp.obj.GetName(), err)
	}
	nncp.vip = nil
	return nil
}

func (r *NetworkReconciler) vipReport(ctx context.Context, pod *corev1.Pod) (vipReport, runnerOutcome) {
	report := vipReport{}
	out := r.Runner.outcome(ctx, pod)
	if out.result != "" {
		if err := json.Unmarshal([]byte(out.result), &report); err != nil {
			report = vipReport{}
		}
	}
	return report, out
}

// refusal says why a pod that should be ready cannot follow the VIP; "" when
// it can, or has time to say so.
func (r *NetworkReconciler) refusal(ctx context.Context, pod *corev1.Pod) string {
	report, out := r.vipReport(ctx, pod)
	switch {
	case report.State == vipRefused:
		return report.Why
	case out.ended:
		return "the pod that checks it ended: " + out.why
	case report.State != vipReady && r.now().Sub(pod.CreationTimestamp.Time) > vipReadyTimeout:
		return "the pod that checks it did not answer in time: " + out.why
	}
	return ""
}

// givesVIP tells whether a node is to give the VIP to another control plane
// before its address moves: it holds the VIP, and another one is ready and
// runs kube-vip on the interface that has its address, so it can take it. Not
// one where a pod gives the VIP away itself: kube-vip may be about to stop
// there.
func (r *NetworkReconciler) givesVIP(ctx context.Context, w *networkWorld, node string) (bool, error) {
	if w.vip == nil || w.vip.kind != haKubeVIP {
		return false, nil
	}
	if _, err := netip.ParseAddr(w.vip.address); err != nil {
		return false, nil // a name: the script could not tell where it is
	}
	lease := &coordinationv1.Lease{}
	if err := r.reader().Get(ctx, types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: kubeVIPLease}, lease); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("read kube-vip's lease: %w", err)
	}
	if ptr.Deref(lease.Spec.HolderIdentity, "") != node {
		return false, nil
	}
	for i := range w.nodes {
		other := &w.nodes[i]
		if other.Name == node || !nodeReady(other) || resolveNodeType(other) == nodeTypeWorker {
			continue
		}
		if pod := w.vipPods[other.Name]; pod != nil && pod.Labels[vipGivesLabel] != "" {
			if report, _ := r.vipReport(ctx, pod); report.State != vipReady {
				continue
			}
		}
		iface := w.vip.iface
		if state := w.states[other.Name]; iface == "" && state != nil {
			iface = state.defaultRouteInterface()
		}
		if iface == "" {
			continue // nothing tells where its kube-vip has to be
		}
		if runs, err := r.kubeVIPRuns(ctx, other.Name, iface); err != nil || runs {
			return runs, err
		}
	}
	return false, nil
}

// armVIP makes sure that the VIP follows the move of a node's plan, before
// the NNCP that moves the address is written, and that another control plane
// has the VIP by then, when one can. last: all else is ready for the NNCP, so
// the VIP can be given away now; not for one that the API server refused
// already, which had its try. ready: it can be written now.
func (r *NetworkReconciler) armVIP(ctx context.Context, w *networkWorld, node string, move *vipMove, last bool) (ready bool, err error) {
	pod := w.vipPods[node]
	if pod == nil {
		i := slices.IndexFunc(w.nodes, func(n corev1.Node) bool { return n.Name == node })
		if i < 0 {
			return false, nil // it left the cluster
		}
		gives := false
		if last {
			if gives, err = r.givesVIP(ctx, w, node); err != nil {
				return false, err
			}
		}
		return false, r.startVIPPod(ctx, w, &w.nodes[i], move, false, gives)
	}
	if pod.DeletionTimestamp != nil {
		return false, nil
	}
	old := r.now().Sub(pod.CreationTimestamp.Time) > vipReadyFor
	if pod.Labels[vipLabel] != move.Key || old {
		return false, r.endVIPPod(ctx, w, pod)
	}
	report, out := r.vipReport(ctx, pod)
	if out.ended || report.State != vipReady || report.Default != move.From {
		return false, nil
	}
	if pod.Labels[vipGivesLabel] != "" {
		logf.FromContext(ctx).Info("before the node's address moves, another control plane gets the API VIP", "node", node, "gave", report.Gave)
		return true, nil
	}
	if !last {
		return true, nil
	}
	// The pod that checked the node gives nothing away: the next one does.
	gives, err := r.givesVIP(ctx, w, node)
	if err != nil {
		return false, err
	}
	if gives {
		return false, r.endVIPPod(ctx, w, pod)
	}
	return true, nil
}

func (r *NetworkReconciler) startVIPPod(ctx context.Context, w *networkWorld, node *corev1.Node, move *vipMove, resume, gives bool) error {
	if r.Runner == nil {
		return fmt.Errorf("the API VIP of node %s must follow its address, and there is no NodeRunner", node.Name)
	}
	labels := map[string]string{vipLabel: move.Key, runnerNodeLabel: shortName(node.Name)}
	if gives {
		labels[vipGivesLabel] = labelTrue
	}
	pod := r.Runner.pod(vipPodName(node.Name), node, vipScript(w.vip, move, resume, gives), labels, vipPodDeadline)
	if err := r.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create the pod %s: %w", pod.Name, err)
	}
	return nil
}

func (r *NetworkReconciler) endVIPPod(ctx context.Context, w *networkWorld, pod *corev1.Pod) error {
	if pod.DeletionTimestamp != nil {
		return nil
	}
	if err := r.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete the pod %s: %w", pod.Name, err)
	}
	now := pod.DeepCopy()
	at := metav1.NewTime(r.now())
	now.DeletionTimestamp = &at
	w.vipPods[pod.Spec.NodeName] = now
	return nil
}

// vipMoveOfNNCP is the move the VIP has still to follow, as the NNCP says.
func vipMoveOfNNCP(policy *unstructured.Unstructured) *vipMove {
	raw := policy.GetAnnotations()[networkVIPAnnotation]
	m := &vipMove{}
	if raw == "" || json.Unmarshal([]byte(raw), m) != nil || m.To == "" {
		return nil
	}
	return m
}
