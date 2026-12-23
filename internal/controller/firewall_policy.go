package controller

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The node firewall, the part that reads no cluster: the FirewallRules of
// a node as the content of its firewalld policy k4all, the firewall-cmd
// commands that take the node's policy there, the script that runs them,
// and the node's report.
//
// The policy has ingress zone ANY, egress zone HOST, target CONTINUE and
// priority -100: it is asked before the zones, accepts what the rules
// open, and leaves everything else to the zones as before. Openings only:
// nothing here can close a port that a zone opens.

// firewallEntry is one opening of the policy: a port or a range of one
// protocol, from anywhere or from one subnet.
type firewallEntry struct {
	// ports is a port (6789) or a range (6789-6790).
	ports string
	// protocol is tcp, udp or sctp.
	protocol string
	// source is a subnet in canonical form; empty for anywhere.
	source string
	// raw is a rich rule of the node's policy that is no opening of k4all's
	// making, as firewalld prints it: it is removed by that text.
	raw string
}

// text is the entry as the status shows it, and its identity:
// "6789-6790/tcp from 192.168.7.0/24".
func (e firewallEntry) text() string {
	switch {
	case e.raw != "":
		return e.raw
	case e.source != "":
		return fmt.Sprintf("%s/%s from %s", e.ports, e.protocol, e.source)
	}
	return e.ports + "/" + e.protocol
}

// richRule is the firewalld rich rule of an entry with a source. The
// family is the source's: firewalld refuses an IPv6 source in an ipv4
// rule.
func (e firewallEntry) richRule() string {
	if e.raw != "" {
		return e.raw
	}
	family := "ipv4"
	if prefix, err := netip.ParsePrefix(e.source); err == nil && prefix.Addr().Is6() {
		family = "ipv6"
	}
	return fmt.Sprintf(`rule family="%s" source address="%s" port port="%s" protocol="%s" accept`, family, e.source, e.ports, e.protocol)
}

// args are the firewall-cmd arguments that add the entry to the policy, or
// remove it.
func (e firewallEntry) args(add bool) []string {
	verb := "--remove"
	if add {
		verb = "--add"
	}
	if e.source == "" && e.raw == "" {
		return []string{"--policy", k4allv1alpha1.FirewallPolicyName, verb + "-port", e.ports + "/" + e.protocol}
	}
	return []string{"--policy", k4allv1alpha1.FirewallPolicyName, verb + "-rich-rule", e.richRule()}
}

// firewallRuleEntries are the openings of a FirewallRule, or why it opens
// nothing: a rule with a source that is no subnet, or with a network that
// has none, must not open its ports to everybody instead. networks are
// the ClusterNetworks' cidrs, by name; a network without one has "".
func firewallRuleEntries(rule *k4allv1alpha1.FirewallRule, networks map[string]string) ([]firewallEntry, string) {
	var sources []string
	seen := map[string]bool{}
	add := func(cidr, what string) string {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			// A single address is a subnet of one.
			addr, addrErr := netip.ParseAddr(cidr)
			if addrErr != nil {
				return fmt.Sprintf("%s %q is not a subnet: write it like 192.168.7.0/24", what, cidr)
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if text := prefix.Masked().String(); !seen[text] {
			seen[text] = true
			sources = append(sources, text)
		}
		return ""
	}
	for _, s := range rule.Spec.Sources {
		if why := add(s, "the source"); why != "" {
			return nil, why
		}
	}
	if name := rule.Spec.Network; name != "" {
		cidr, known := networks[name]
		switch {
		case !known:
			return nil, fmt.Sprintf("the network %s does not exist", name)
		case cidr == "":
			return nil, fmt.Sprintf("the network %s has no cidr: give it one, or name the sources", name)
		}
		if why := add(cidr, "the cidr of the network "+name); why != "" {
			return nil, why
		}
	}
	var out []firewallEntry
	for _, p := range rule.Spec.Ports {
		if p.Port < 1 || p.Port > 65535 {
			return nil, fmt.Sprintf("%d is not a port", p.Port)
		}
		ports := fmt.Sprint(p.Port)
		if p.EndPort != nil && *p.EndPort != p.Port {
			if *p.EndPort < p.Port || *p.EndPort > 65535 {
				return nil, fmt.Sprintf("%d-%d is not a range of ports", p.Port, *p.EndPort)
			}
			ports = fmt.Sprintf("%d-%d", p.Port, *p.EndPort)
		}
		protocol := "tcp"
		switch p.Protocol {
		case "", "TCP":
		case "UDP":
			protocol = "udp"
		case "SCTP":
			protocol = "sctp"
		default:
			return nil, fmt.Sprintf("%q is not a protocol: TCP, UDP or SCTP", p.Protocol)
		}
		if len(sources) == 0 {
			out = append(out, firewallEntry{ports: ports, protocol: protocol})
		}
		for _, s := range sources {
			out = append(out, firewallEntry{ports: ports, protocol: protocol, source: s})
		}
	}
	return out, ""
}

// firewallPolicy is the content of a node's policy: the entries of its
// rules, each once, in a fixed order.
func firewallPolicy(entries []firewallEntry) []firewallEntry {
	byText := map[string]firewallEntry{}
	for _, e := range entries {
		byText[e.text()] = e
	}
	out := make([]firewallEntry, 0, len(byText))
	for _, text := range sortedKeys(byText) {
		out = append(out, byText[text])
	}
	return out
}

// firewallHash names a policy's content; "" for an empty one: the node
// has, or should have, no opening of k4all.
func firewallHash(policy []firewallEntry) string {
	if len(policy) == 0 {
		return ""
	}
	return hashHex([]byte(strings.Join(firewallTexts(policy), "\n")), 16)
}

// firewallTexts are a policy's entries as text, sorted.
func firewallTexts(policy []firewallEntry) []string {
	out := make([]string, 0, len(policy))
	for _, e := range policy {
		out = append(out, e.text())
	}
	sort.Strings(out)
	return out
}

// firewallDiff is what to add to current and what to remove from it to
// get wanted, both in order.
func firewallDiff(current, wanted []firewallEntry) (add, remove []firewallEntry) {
	has := func(list []firewallEntry, e firewallEntry) bool {
		for _, other := range list {
			if other.text() == e.text() {
				return true
			}
		}
		return false
	}
	for _, e := range firewallPolicy(wanted) {
		if !has(current, e) {
			add = append(add, e)
		}
	}
	for _, e := range firewallPolicy(current) {
		if !has(wanted, e) {
			remove = append(remove, e)
		}
	}
	return add, remove
}

// firewallApply is a change of a node's policy: from what the node last
// reported to what its rules ask.
type firewallApply struct {
	wanted []firewallEntry
	// runtime and permanent are the node's policy as it reported it: the
	// running firewall, and the configuration it starts from.
	runtime, permanent []firewallEntry
}

// commands are the firewall-cmd argument lists of a change: what the
// running firewall gets (add, then remove), how that is undone, and what
// the permanent configuration gets once the node still reaches the API
// server. The permanent ones start with --permanent.
func (a firewallApply) commands() (add, remove, undo, permanent [][]string) {
	adds, removes := firewallDiff(a.runtime, a.wanted)
	for _, e := range adds {
		add = append(add, e.args(true))
		undo = append(undo, e.args(false))
	}
	for _, e := range removes {
		remove = append(remove, e.args(false))
		undo = append(undo, e.args(true))
	}
	adds, removes = firewallDiff(a.permanent, a.wanted)
	for _, e := range adds {
		permanent = append(permanent, append([]string{"--permanent"}, e.args(true)...))
	}
	for _, e := range removes {
		permanent = append(permanent, append([]string{"--permanent"}, e.args(false)...))
	}
	return add, remove, undo, permanent
}

// shellFunction is a shell function that runs firewall-cmd with each of
// the argument lists and stops at the first that fails.
func shellFunction(name string, commands [][]string) string {
	var b strings.Builder
	b.WriteString(name + "() {\n")
	for _, args := range commands {
		quoted := make([]string, 0, len(args))
		for _, a := range args {
			quoted = append(quoted, shQuote(a))
		}
		b.WriteString("\tfw " + strings.Join(quoted, " ") + " || return 1\n")
	}
	b.WriteString("\treturn 0\n}\n")
	return b.String()
}

// firewallScript is the script that reads a node's firewall and, with
// apply, changes its policy first. apiServer is where the node's API
// server is (host:port) when its kubelet.conf does not say; "" for
// unknown. Every value in it was made here from parsed ports and subnets,
// or is quoted: no free text reaches the shell unquoted.
func firewallScript(node string, apply *firewallApply, apiServer string) (string, error) {
	if !nodeNamePattern.MatchString(node) {
		return "", fmt.Errorf("%q is not a node name", node)
	}
	if apiServer != "" {
		if _, err := netip.ParseAddrPort(apiServer); err != nil {
			return "", fmt.Errorf("%q is not an API server address", apiServer)
		}
	}
	vars := []string{
		"NODE=" + shQuote(node),
		"POLICY=" + shQuote(k4allv1alpha1.FirewallPolicyName),
		"API_DEFAULT=" + shQuote(apiServer),
		"MARK=" + shQuote(strings.TrimSpace(runnerResultMarker)),
	}
	functions := ""
	if apply == nil {
		vars = append(vars, "APPLY=0", "WANTED=0")
	} else {
		add, remove, undo, permanent := apply.commands()
		vars = append(vars, "APPLY=1", fmt.Sprintf("WANTED=%d", len(firewallPolicy(apply.wanted))))
		functions = shellFunction("run_adds", add) + shellFunction("run_removes", remove) +
			shellFunction("run_undo", undo) + shellFunction("run_permanent", permanent)
	}
	return strings.Join(vars, "\n") + "\n" + functions + firewallBody, nil
}

// firewallBody is the script after its variables and the commands of the
// change. POSIX sh: it runs under the node's /bin/sh.
//
// The order of a change, and why:
//  1. The node checks that it reaches the API server, before anything (three
//     tries). If it does not, or cannot tell, nothing changes (unchecked):
//     nothing could tell whether the change cut it off.
//  2. A policy is born in the permanent configuration only, and reaches
//     the running firewall with a reload. So a node without the policy
//     gets it empty (an empty policy with target CONTINUE changes
//     nothing), then one reload. That is the only reload k4all ever does,
//     and only when the running firewall has nothing its permanent
//     configuration lacks (but the interfaces' zones, which a reload
//     keeps): the reload would drop it (unsaved), and nothing changes.
//  3. The running firewall gets the change.
//  4. The node checks again that it reaches the API server. If not, the
//     change is taken back from the running firewall, command by command
//     (no reload), a policy just made goes from the permanent
//     configuration (the running one keeps it, empty), and nothing else
//     permanent was written.
//  5. Only then the permanent policy gets the same change, by its own
//     commands. Not --runtime-to-permanent: that would also make
//     permanent whatever others added to the running firewall.
//
// Two changes never run at once on a node: the script of a pod that was let
// go (its kubelet did not answer) may run still, and would mix its commands
// with those of the next. A lock of the host, held until the script ends,
// however it ends, says so; the one that finds it held changes nothing
// (busy), as what it was made from may no longer be so. A host without
// flock, or whose /run cannot be written, changes without it.
const firewallBody = `set -u
export LC_ALL=C
# A change is not left halfway: when its pod is ended, it ends first.
[ "$APPLY" = 1 ] && trap '' TERM
LOCK=/run/k4all-firewall.lock
applied=""
checked="none"
err=""

clean() { printf '%s' "$1" | tr -d '"\\' | tr '\n\t' '  ' | cut -c 1-400; }

# words to JSON strings
jlist() {
	sep=""
	for word in $1; do
		printf '%s"%s"' "$sep" "$(clean "$word")"
		sep=","
	done
}

# lines to JSON strings
jlines() { printf '%s\n' "$1" | sed -n '/./{s/\\/\\\\/g;s/"/\\"/g;s/.*/"&"/;p;}' | tr '\n' ',' | sed 's/,$//'; }

fw() {
	out=$(firewall-cmd "$@" 2>&1) || {
		err="firewall-cmd $*: $out"
		return 1
	}
}

has_policy() {
	case " $(printf '%s' "$1" | tr '\n' ' ') " in *" $POLICY "*) return 0 ;; esac
	return 1
}

running() { command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; }

# The policy, empty: it accepts nothing yet, and passes everything on.
# created says that this run made it.
created=0
make_policy() {
	fw --permanent --new-policy "$POLICY" || return 1
	created=1
	fw --permanent --policy "$POLICY" --set-target CONTINUE &&
		fw --permanent --policy "$POLICY" --set-priority -100 &&
		fw --permanent --policy "$POLICY" --add-ingress-zone ANY &&
		fw --permanent --policy "$POLICY" --add-egress-zone HOST
}

# A policy this run made goes again from the permanent configuration.
drop_new() {
	if [ "$created" = 1 ]; then
		fw --permanent --delete-policy "$POLICY" || true
	fi
}

# The configuration of the zones and of the policies but k4all's, without
# what a reload keeps: the zones' interfaces, and the active marks.
config() {
	{
		firewall-cmd "$@" --list-all-zones
		firewall-cmd "$@" --list-all-policies
	} 2>/dev/null | sed -e 's/^\([^[:space:]][^[:space:]]*\) (.*)$/\1/' -e '/^[[:space:]]*interfaces:/d' \
		-e '/^[[:space:]]*$/d' -e "/^$POLICY\$/,/^[^[:space:]]/{/^$POLICY\$/d;/^[[:space:]]/d;}"
}

# Where the node's API server is: what its kubelet talks to.
API=$(sed -n 's|^ *server: *https://\([^/ ]*\).*|\1|p' /etc/kubernetes/kubelet.conf 2>/dev/null | head -n 1)
[ -n "$API" ] || API="$API_DEFAULT"
API_PORT="${API##*:}"
API_HOST="${API%:*}"
API_HOST="${API_HOST#[}"
API_HOST="${API_HOST%]}"

# 0: the API server answers; 1: it does not; 2: no way to tell.
check() {
	[ -n "$API_HOST" ] || return 2
	if command -v curl >/dev/null 2>&1; then
		curl -sk -o /dev/null --max-time 5 "https://$API/healthz" && return 0
		return 1
	fi
	if command -v bash >/dev/null 2>&1 && command -v timeout >/dev/null 2>&1; then
		timeout 5 bash -c 'exec 3<>"/dev/tcp/$0/$1"' "$API_HOST" "$API_PORT" 2>/dev/null && return 0
		return 1
	fi
	return 2
}

# The API server answers, within three tries.
reaches() {
	tries=0
	until check; do
		tries=$((tries + 1))
		[ "$tries" -ge 3 ] && return 1
		sleep 2
	done
}

# This is the only change that runs. The subshell tries the file first: a
# failed redirection of exec would end the script.
alone() {
	command -v flock >/dev/null 2>&1 || return 0
	(: >>"$LOCK") 2>/dev/null || return 0
	exec 9>>"$LOCK"
	flock -n 9
}

change() {
	if ! alone; then
		applied="busy"
		return
	fi
	if ! has_policy "$(firewall-cmd --get-policies 2>/dev/null)" && [ "$WANTED" = 0 ]; then
		# Nothing to open, and the running firewall has no policy: the
		# permanent one goes too, which changes nothing that runs.
		if has_policy "$(firewall-cmd --permanent --get-policies 2>/dev/null)"; then
			fw --permanent --delete-policy "$POLICY" || { applied="error: $err"; return; }
		fi
		applied="ok"
		return
	fi

	if ! reaches; then
		applied="unchecked"
		return
	fi
	if ! has_policy "$(firewall-cmd --get-policies 2>/dev/null)"; then
		if [ "$(config)" != "$(config --permanent)" ]; then
			applied="unsaved"
			return
		fi
		if ! has_policy "$(firewall-cmd --permanent --get-policies 2>/dev/null)"; then
			make_policy || { failure="$err"; drop_new; applied="error: $failure"; return; }
		fi
		fw --reload || { failure="$err"; drop_new; applied="error: $failure"; return; }
	fi

	if ! run_adds || ! run_removes; then
		failure="$err"
		run_undo
		drop_new
		applied="error: $failure"
		return
	fi
	checked="api"
	if ! reaches; then
		run_undo
		drop_new
		applied="check-failed"
		return
	fi

	if [ "$WANTED" = 0 ]; then
		if has_policy "$(firewall-cmd --permanent --get-policies 2>/dev/null)"; then
			fw --permanent --delete-policy "$POLICY" || { applied="error: $err"; return; }
		fi
	else
		if ! has_policy "$(firewall-cmd --permanent --get-policies 2>/dev/null)"; then
			make_policy || { applied="error: $err"; return; }
		fi
		run_permanent || { applied="error: $err"; return; }
	fi
	applied="ok"
}

if ! running; then
	printf '%s {"node":"%s","running":false}\n' "$MARK" "$NODE"
	exit 0
fi
[ "$APPLY" = 1 ] && change

zones=""
for zone in $(firewall-cmd --get-active-zones 2>/dev/null | sed -n 's/^\([^ ][^ ]*\).*/\1/p'); do
	zones="$zones${zones:+,}{\"name\":\"$(clean "$zone")\""
	zones="$zones,\"interfaces\":[$(jlist "$(firewall-cmd --zone="$zone" --list-interfaces 2>/dev/null)")]"
	zones="$zones,\"services\":[$(jlist "$(firewall-cmd --zone="$zone" --list-services 2>/dev/null)")]"
	zones="$zones,\"ports\":[$(jlist "$(firewall-cmd --zone="$zone" --list-ports 2>/dev/null)")]}"
done

policy=false ports="" rules=""
if has_policy "$(firewall-cmd --get-policies 2>/dev/null)"; then
	policy=true
	ports=$(jlist "$(firewall-cmd --policy "$POLICY" --list-ports 2>/dev/null)")
	rules=$(jlines "$(firewall-cmd --policy "$POLICY" --list-rich-rules 2>/dev/null)")
fi
permanent=false pports="" prules=""
if has_policy "$(firewall-cmd --permanent --get-policies 2>/dev/null)"; then
	permanent=true
	pports=$(jlist "$(firewall-cmd --permanent --policy "$POLICY" --list-ports 2>/dev/null)")
	prules=$(jlines "$(firewall-cmd --permanent --policy "$POLICY" --list-rich-rules 2>/dev/null)")
fi

printf '%s {"node":"%s","running":true,"defaultZone":"%s","zones":[%s],"policy":%s,"ports":[%s],"richRules":[%s],"permanent":%s,"permanentPorts":[%s],"permanentRichRules":[%s],"applied":"%s","checked":"%s"}\n' \
	"$MARK" "$NODE" "$(clean "$(firewall-cmd --get-default-zone 2>/dev/null)")" "$zones" \
	"$policy" "$ports" "$rules" "$permanent" "$pports" "$prules" "$(clean "$applied")" "$checked"
exit 0
`

// How a change went, in a node's report.
const (
	firewallApplied     = "ok"
	firewallCheckFailed = "check-failed"
	// firewallUnchecked: the node did not reach the API server before the
	// change, or could not tell: nothing changed.
	firewallUnchecked = "unchecked"
	// firewallUnsaved: the policy had to be made, and the running firewall
	// had changes its permanent configuration lacks, which the reload
	// would drop: nothing changed.
	firewallUnsaved = "unsaved"
	// firewallBusy: another change ran on the node: nothing changed.
	firewallBusy = "busy"
)

// firewallReport is the JSON a node's firewall script prints.
type firewallReport struct {
	Node        string `json:"node"`
	Running     bool   `json:"running"`
	DefaultZone string `json:"defaultZone"`
	Zones       []struct {
		Name       string   `json:"name"`
		Interfaces []string `json:"interfaces"`
		Services   []string `json:"services"`
		Ports      []string `json:"ports"`
	} `json:"zones"`
	// Policy: the running firewall has the policy k4all, with these ports
	// and rich rules; Permanent: the same of the permanent configuration.
	Policy             bool     `json:"policy"`
	Ports              []string `json:"ports"`
	RichRules          []string `json:"richRules"`
	Permanent          bool     `json:"permanent"`
	PermanentPorts     []string `json:"permanentPorts"`
	PermanentRichRules []string `json:"permanentRichRules"`
	// Applied is how a change went: ok, check-failed, or "error: ...";
	// empty for a read. Checked is "api" when the node checked the API
	// server after the change.
	Applied string `json:"applied"`
	Checked string `json:"checked"`
}

// parseFirewallReport reads a node's report.
func parseFirewallReport(raw string) (firewallReport, error) {
	var report firewallReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		return report, fmt.Errorf("the node's firewall report is not readable: %w", err)
	}
	return report, nil
}

var (
	portTokenPattern = regexp.MustCompile(`^([0-9]+(?:-[0-9]+)?)/(tcp|udp|sctp)$`)
	richRulePattern  = regexp.MustCompile(`^rule family="(?:ipv4|ipv6)" source address="([^"]+)" port port="([0-9]+(?:-[0-9]+)?)" protocol="(tcp|udp|sctp)" accept$`)
)

// reportedEntries are a policy's entries from its ports and its rich
// rules as firewalld lists them. A rich rule that is no opening of
// k4all's making stays as its text: the policy is k4all's whole, and the
// next change removes it.
func reportedEntries(ports, richRules []string) []firewallEntry {
	var out []firewallEntry
	for _, p := range ports {
		if m := portTokenPattern.FindStringSubmatch(strings.TrimSpace(p)); m != nil {
			out = append(out, firewallEntry{ports: m[1], protocol: m[2]})
		}
	}
	for _, r := range richRules {
		r = strings.TrimSpace(r)
		entry := firewallEntry{raw: r}
		if m := richRulePattern.FindStringSubmatch(r); m != nil {
			source := m[1]
			if prefix, err := netip.ParsePrefix(source); err == nil {
				source = prefix.Masked().String()
			} else if addr, err := netip.ParseAddr(source); err == nil {
				source = netip.PrefixFrom(addr, addr.BitLen()).String()
			}
			entry = firewallEntry{ports: m[2], protocol: m[3], source: source}
		}
		out = append(out, entry)
	}
	return firewallPolicy(out)
}

// runtime and permanent are the policy the node reported.
func (r firewallReport) runtime() []firewallEntry { return reportedEntries(r.Ports, r.RichRules) }
func (r firewallReport) permanent() []firewallEntry {
	return reportedEntries(r.PermanentPorts, r.PermanentRichRules)
}

// status is NodeConfig.status.firewall of a report; observedAt is left to
// the caller.
func (r firewallReport) status() *k4allv1alpha1.NodeFirewallStatus {
	out := &k4allv1alpha1.NodeFirewallStatus{Running: r.Running}
	if !r.Running {
		return out
	}
	out.DefaultZone = r.DefaultZone
	out.AppliedHash = firewallHash(r.runtime())
	out.K4allPorts = firewallTexts(r.runtime())
	if len(out.K4allPorts) == 0 {
		out.K4allPorts = nil
	}
	for _, z := range r.Zones {
		out.Zones = append(out.Zones, k4allv1alpha1.FirewallZoneStatus{Name: z.Name, Interfaces: z.Interfaces, Services: z.Services, Ports: z.Ports})
	}
	return out
}
