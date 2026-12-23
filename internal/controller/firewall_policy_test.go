package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

func fwPort(port int32, end int32, protocol string) k4allv1alpha1.FirewallPort {
	p := k4allv1alpha1.FirewallPort{Port: port, Protocol: protocol}
	if end > 0 {
		p.EndPort = &end
	}
	return p
}

func fwRule(name string, ports []k4allv1alpha1.FirewallPort, sources ...string) *k4allv1alpha1.FirewallRule {
	return &k4allv1alpha1.FirewallRule{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: k4allv1alpha1.FirewallRuleSpec{Ports: ports, Sources: sources}}
}

// A rule's openings: a plain port without a source, a rich rule per
// source, of the source's family; a network adds its cidr.
func TestFirewallRuleEntries(t *testing.T) {
	networks := map[string]string{"storage": "192.168.7.0/24", "bare": ""}
	onNetwork := func(r *k4allv1alpha1.FirewallRule, network string) *k4allv1alpha1.FirewallRule {
		r.Spec.Network = network
		return r
	}
	tests := []struct {
		name string
		rule *k4allv1alpha1.FirewallRule
		want []string
		args [][]string
		err  string
	}{
		{name: "a port from anywhere", rule: fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "")}),
			want: []string{"8080/tcp"}, args: [][]string{{"--policy", "k4all", "--add-port", "8080/tcp"}}},
		{name: "a range, UDP", rule: fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(6789, 6790, "UDP")}),
			want: []string{"6789-6790/udp"}, args: [][]string{{"--policy", "k4all", "--add-port", "6789-6790/udp"}}},
		{name: "a range of one port is a port", rule: fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(80, 80, "SCTP")}),
			want: []string{"80/sctp"}},
		{name: "a source makes a rich rule, the subnet in its canonical form",
			rule: fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(6789, 6790, "TCP")}, "192.168.7.9/24"),
			want: []string{"6789-6790/tcp from 192.168.7.0/24"},
			args: [][]string{{"--policy", "k4all", "--add-rich-rule",
				`rule family="ipv4" source address="192.168.7.0/24" port port="6789-6790" protocol="tcp" accept`}}},
		{name: "an IPv6 source is an ipv6 rule",
			rule: fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(3300, 0, "TCP")}, "2001:db8:7::/64"),
			want: []string{"3300/tcp from 2001:db8:7::/64"},
			args: [][]string{{"--policy", "k4all", "--add-rich-rule",
				`rule family="ipv6" source address="2001:db8:7::/64" port port="3300" protocol="tcp" accept`}}},
		{name: "a single address is a subnet of one",
			rule: fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(22, 0, "TCP")}, "192.168.7.5"),
			want: []string{"22/tcp from 192.168.7.5/32"}},
		{name: "ports times sources",
			rule: fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(1, 0, "TCP"), fwPort(2, 0, "UDP")}, "10.0.0.0/8", "10.1.0.0/16"),
			want: []string{"1/tcp from 10.0.0.0/8", "1/tcp from 10.1.0.0/16", "2/udp from 10.0.0.0/8", "2/udp from 10.1.0.0/16"}},
		{name: "a network's cidr joins the sources, once",
			rule: onNetwork(fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(6789, 0, "TCP")}, "192.168.7.0/24", "10.0.0.0/8"), "storage"),
			want: []string{"6789/tcp from 192.168.7.0/24", "6789/tcp from 10.0.0.0/8"}},
		{name: "a network alone", rule: onNetwork(fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(6789, 0, "TCP")}), "storage"),
			want: []string{"6789/tcp from 192.168.7.0/24"}},
		// What cannot be resolved opens nothing: never the ports to everybody.
		{name: "an unknown network", rule: onNetwork(fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(6789, 0, "TCP")}), "nope"),
			err: "the network nope does not exist"},
		{name: "a network without a cidr", rule: onNetwork(fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(6789, 0, "TCP")}), "bare"),
			err: "the network bare has no cidr"},
		{name: "a source that is no subnet", rule: fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(6789, 0, "TCP")}, `10.0.0.0/8" accept; reboot`),
			err: "is not a subnet"},
		{name: "a protocol that is none", rule: fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(6789, 0, "ICMP")}), err: "is not a protocol"},
		{name: "a range that ends before it starts", rule: fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(90, 80, "TCP")}), err: "is not a range"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entries, why := firewallRuleEntries(tt.rule, networks)
			if tt.err != "" {
				if !strings.Contains(why, tt.err) || entries != nil {
					t.Fatalf("entries %v, why %q; want none, %q", entries, why, tt.err)
				}
				return
			}
			var got []string
			var args [][]string
			for _, e := range entries {
				got = append(got, e.text())
				args = append(args, e.args(true))
			}
			if why != "" || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("entries = %v (%s), want %v", got, why, tt.want)
			}
			if tt.args != nil && !reflect.DeepEqual(args, tt.args) {
				t.Errorf("args = %v, want %v", args, tt.args)
			}
		})
	}
}

// A node's policy is its rules' entries, each once, in one order whatever
// the rules' order: its hash names the content.
func TestFirewallPolicyAndHash(t *testing.T) {
	a := firewallEntry{ports: "6789", protocol: "tcp", source: "192.168.7.0/24"}
	b := firewallEntry{ports: "80", protocol: "tcp"}
	c := firewallEntry{ports: "53", protocol: "udp"}
	one := firewallPolicy([]firewallEntry{a, b, c, b})
	two := firewallPolicy([]firewallEntry{c, a, b})
	if !reflect.DeepEqual(one, two) || len(one) != 3 {
		t.Errorf("policies differ: %v, %v", one, two)
	}
	if firewallHash(one) != firewallHash(two) || firewallHash(one) == firewallHash(two[:2]) || len(firewallHash(one)) != 16 {
		t.Errorf("hashes: %q, %q", firewallHash(one), firewallHash(two))
	}
	if firewallHash(nil) != "" {
		t.Error("an empty policy has a hash")
	}
	if want := []string{"53/udp", "6789/tcp from 192.168.7.0/24", "80/tcp"}; !reflect.DeepEqual(firewallTexts(one), want) {
		t.Errorf("texts = %v, want %v", firewallTexts(one), want)
	}
}

// The commands of a change: add what lacks, remove what is too much (a
// foreign rich rule by its own text), undo both, and the same on the
// permanent configuration from what that one has.
func TestFirewallCommands(t *testing.T) {
	keep := firewallEntry{ports: "80", protocol: "tcp"}
	gone := firewallEntry{ports: "81", protocol: "tcp"}
	fresh := firewallEntry{ports: "6789", protocol: "tcp", source: "192.168.7.0/24"}
	foreign := firewallEntry{raw: `rule family="ipv4" service name="ssh" accept`}
	apply := firewallApply{wanted: []firewallEntry{keep, fresh}, runtime: []firewallEntry{keep, gone, foreign}, permanent: []firewallEntry{gone}}
	add, remove, undo, permanent := apply.commands()

	rich := `rule family="ipv4" source address="192.168.7.0/24" port port="6789" protocol="tcp" accept`
	if want := [][]string{{"--policy", "k4all", "--add-rich-rule", rich}}; !reflect.DeepEqual(add, want) {
		t.Errorf("add = %v", add)
	}
	if want := [][]string{{"--policy", "k4all", "--remove-port", "81/tcp"},
		{"--policy", "k4all", "--remove-rich-rule", `rule family="ipv4" service name="ssh" accept`}}; !reflect.DeepEqual(remove, want) {
		t.Errorf("remove = %v", remove)
	}
	if want := [][]string{{"--policy", "k4all", "--remove-rich-rule", rich}, {"--policy", "k4all", "--add-port", "81/tcp"},
		{"--policy", "k4all", "--add-rich-rule", `rule family="ipv4" service name="ssh" accept`}}; !reflect.DeepEqual(undo, want) {
		t.Errorf("undo = %v", undo)
	}
	if want := [][]string{{"--permanent", "--policy", "k4all", "--add-rich-rule", rich}, {"--permanent", "--policy", "k4all", "--add-port", "80/tcp"},
		{"--permanent", "--policy", "k4all", "--remove-port", "81/tcp"}}; !reflect.DeepEqual(permanent, want) {
		t.Errorf("permanent = %v", permanent)
	}
	// Whatever a node reports reaches the shell in quotes.
	hostile := shellFunction("run_removes", [][]string{{"--remove-rich-rule", `x'; reboot; '`}})
	if !strings.Contains(hostile, `fw '--remove-rich-rule' 'x'\''; reboot; '\'''`) {
		t.Errorf("quoting: %s", hostile)
	}
}

func TestParseFirewallReport(t *testing.T) {
	raw := `{"node":"n1","running":true,"defaultZone":"public","zones":[{"name":"public","interfaces":["ens18"],"services":["ssh","dhcpv6-client"],"ports":["6443/tcp","10250/tcp"]}],` +
		`"policy":true,"ports":["80/tcp","6789-6790/udp"],"richRules":["rule family=\"ipv4\" source address=\"192.168.7.9/24\" port port=\"6789\" protocol=\"tcp\" accept","rule family=\"ipv4\" service name=\"ssh\" accept"],` +
		`"permanent":true,"permanentPorts":["80/tcp"],"permanentRichRules":[],"applied":"ok","checked":"api"}`
	report, err := parseFirewallReport(raw)
	if err != nil || !report.Running || report.Applied != "ok" {
		t.Fatalf("report %+v, %v", report, err)
	}
	want := []string{"6789-6790/udp", "6789/tcp from 192.168.7.0/24", "80/tcp", `rule family="ipv4" service name="ssh" accept`}
	if got := firewallTexts(report.runtime()); !reflect.DeepEqual(got, want) {
		t.Errorf("runtime = %v, want %v", got, want)
	}
	if got := firewallTexts(report.permanent()); !reflect.DeepEqual(got, []string{"80/tcp"}) {
		t.Errorf("permanent = %v", got)
	}
	status := report.status()
	if !status.Running || status.DefaultZone != labZone || status.AppliedHash != firewallHash(report.runtime()) ||
		!reflect.DeepEqual(status.K4allPorts, want) || len(status.Zones) != 1 || status.Zones[0].Interfaces[0] != labNIC ||
		!reflect.DeepEqual(status.Zones[0].Ports, []string{"6443/tcp", "10250/tcp"}) {
		t.Errorf("status = %+v", status)
	}
	// The policy a node has is the one its rules ask when their entries
	// are the same, however firewalld writes them.
	entries, _ := firewallRuleEntries(fwRule("r", []k4allv1alpha1.FirewallPort{fwPort(6789, 0, "TCP")}, "192.168.7.0/24"), nil)
	if add, _ := firewallDiff(report.runtime(), entries); len(add) != 0 {
		t.Errorf("an entry the node has is added again: %v", add)
	}

	stopped, err := parseFirewallReport(`{"node":"n1","running":false}`)
	if err != nil || stopped.Running || stopped.status().AppliedHash != "" || stopped.status().Zones != nil {
		t.Errorf("a node without firewalld: %+v, %v", stopped.status(), err)
	}
	if _, err := parseFirewallReport(`{"node":`); err == nil {
		t.Error("a cut report is read")
	}
}

// fwNode is a node with the stand-in firewall-cmd of testdata/firewalld.
type fwNode struct {
	t     *testing.T
	state string
}

func newFwNode(t *testing.T) *fwNode {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash for the stand-in firewall-cmd")
	}
	return &fwNode{t: t, state: t.TempDir()}
}

// run runs the firewall script on the node and returns its report and the
// firewall-cmd calls it made.
func (n *fwNode) run(apply *firewallApply) (firewallReport, []string) {
	n.t.Helper()
	script, err := firewallScript("n1", apply, "127.0.0.1:6443")
	if err != nil {
		n.t.Fatal(err)
	}
	const lock = "LOCK=/run/k4all-firewall.lock"
	if strings.Count(script, lock) != 1 {
		n.t.Fatalf("no %q in the script", lock)
	}
	script = strings.Replace(script, lock, "LOCK="+shQuote(n.lock()), 1)
	script = `echo $$ >"$FW_STATE/pid"` + "\n" + script
	tools, _ := filepath.Abs(filepath.Join("testdata", "firewalld"))
	_ = os.Remove(filepath.Join(n.state, "log"))
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+tools+":"+os.Getenv("PATH"), "FW_STATE="+n.state)
	out, err := cmd.CombinedOutput()
	if err != nil {
		n.t.Fatalf("the script: %v\n%s", err, out)
	}
	raw, ok := runnerResult(string(out))
	if !ok {
		n.t.Fatalf("no result in:\n%s", out)
	}
	report, err := parseFirewallReport(raw)
	if err != nil {
		n.t.Fatalf("%v:\n%s", err, raw)
	}
	log, _ := os.ReadFile(filepath.Join(n.state, "log"))
	return report, strings.Split(strings.TrimSpace(string(log)), "\n")
}

// flag sets a behaviour of the stand-in firewall-cmd.
func (n *fwNode) flag(name string) {
	n.t.Helper()
	if err := os.WriteFile(filepath.Join(n.state, name), nil, 0o600); err != nil {
		n.t.Fatal(err)
	}
}

// lock is the node's lock file.
func (n *fwNode) lock() string { return filepath.Join(n.state, "lock") }

func called(calls []string, want string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, want) {
			n++
		}
	}
	return n
}

// The script against a firewall-cmd stand-in: the sequence of a change.
func TestFirewallScript_OnAFirewall(t *testing.T) {
	node := newFwNode(t)
	web := firewallEntry{ports: "80", protocol: "tcp"}
	ceph := firewallEntry{ports: "6789-6790", protocol: "tcp", source: "192.168.7.0/24"}

	// A read changes nothing.
	report, calls := node.run(nil)
	if !report.Running || report.Policy || report.DefaultZone != labZone || len(report.Zones) != 1 ||
		!reflect.DeepEqual(report.Zones[0].Services, []string{"ssh", "dhcpv6-client"}) || report.Applied != "" {
		t.Fatalf("read: %+v", report)
	}
	if called(calls, "--add-")+called(calls, "--reload")+called(calls, "--new-policy") != 0 {
		t.Errorf("a read changed the firewall: %v", calls)
	}
	report = firewallScriptFirstChange(t, node, web, ceph)
	firewallScriptLaterChanges(t, node, report, web, ceph)
	firewallScriptLastRuleGoes(t, web, ceph)

	// firewalld stopped: nothing is enforced, nothing is touched.
	if err := os.WriteFile(filepath.Join(node.state, "stopped"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	report, calls = node.run(&firewallApply{wanted: []firewallEntry{web}})
	if report.Running || called(calls, "--add-") != 0 {
		t.Errorf("without firewalld: %+v, %v", report, calls)
	}
}

// firewallScriptFirstChange: the policy is made, empty, and reaches the
// running firewall with the one reload; then the openings, running first.
func firewallScriptFirstChange(t *testing.T, node *fwNode, web, ceph firewallEntry) firewallReport {
	t.Helper()
	report, calls := node.run(&firewallApply{wanted: []firewallEntry{web, ceph}})
	if report.Applied != "ok" || report.Checked != "api" || !report.Policy || !report.Permanent {
		t.Fatalf("first change: %+v\n%v", report, calls)
	}
	want := []string{"6789-6790/tcp from 192.168.7.0/24", "80/tcp"}
	if !reflect.DeepEqual(firewallTexts(report.runtime()), want) || !reflect.DeepEqual(firewallTexts(report.permanent()), want) {
		t.Errorf("policy: running %v, permanent %v", firewallTexts(report.runtime()), firewallTexts(report.permanent()))
	}
	if called(calls, "--reload") != 1 || called(calls, "--runtime-to-permanent") != 0 {
		t.Errorf("reloads: %v", calls)
	}
	for _, setting := range []string{"--set-target CONTINUE", "--set-priority -100", "--add-ingress-zone ANY", "--add-egress-zone HOST"} {
		if called(calls, "--permanent --policy k4all "+setting) != 1 {
			t.Errorf("the policy lacks %q: %v", setting, calls)
		}
	}
	reload, firstAdd, firstPermanentAdd := -1, -1, -1
	for i, c := range calls {
		switch {
		case c == "--reload":
			reload = i
		case strings.HasPrefix(c, "--policy k4all --add-") && firstAdd < 0:
			firstAdd = i
		case strings.HasPrefix(c, "--permanent --policy k4all --add-port") && firstPermanentAdd < 0:
			firstPermanentAdd = i
		}
	}
	if reload >= firstAdd || firstAdd >= firstPermanentAdd {
		t.Errorf("order: reload %d, running %d, permanent %d\n%v", reload, firstAdd, firstPermanentAdd, calls)
	}
	return report
}

// firewallScriptLaterChanges: a change after the first one, one that cuts
// the node off the API server, one firewalld refuses, and one that would
// close the API server's port.
func firewallScriptLaterChanges(t *testing.T, node *fwNode, report firewallReport, web, ceph firewallEntry) {
	t.Helper()
	// A later change: no reload, only what differs.
	dns := firewallEntry{ports: "53", protocol: "udp"}
	report, calls := node.run(&firewallApply{wanted: []firewallEntry{ceph, dns}, runtime: report.runtime(), permanent: report.permanent()})
	want := []string{"53/udp", "6789-6790/tcp from 192.168.7.0/24"}
	if report.Applied != "ok" || !reflect.DeepEqual(firewallTexts(report.runtime()), want) || !reflect.DeepEqual(firewallTexts(report.permanent()), want) {
		t.Errorf("second change: %+v", report)
	}
	if called(calls, "--reload") != 0 || called(calls, "--new-policy") != 0 || called(calls, "6789-6790") != 0 {
		t.Errorf("a later change did more than it had to: %v", calls)
	}

	// A change after which the node does not reach the API server is
	// taken back from the running firewall; nothing permanent changes.
	api := firewallEntry{ports: "6443", protocol: "tcp"}
	report, _ = node.run(&firewallApply{wanted: []firewallEntry{ceph, dns, api}, runtime: report.runtime(), permanent: report.permanent()})
	withAPI := report
	report, calls = node.run(&firewallApply{wanted: []firewallEntry{ceph}, runtime: withAPI.runtime(), permanent: withAPI.permanent()})
	if report.Applied != firewallCheckFailed {
		t.Fatalf("a change that cuts the API server off: %+v\n%v", report, calls)
	}
	if !reflect.DeepEqual(firewallTexts(report.runtime()), firewallTexts(withAPI.runtime())) ||
		!reflect.DeepEqual(firewallTexts(report.permanent()), firewallTexts(withAPI.permanent())) {
		t.Errorf("after the failed check: running %v, permanent %v", firewallTexts(report.runtime()), firewallTexts(report.permanent()))
	}
	if called(calls, "--permanent --policy k4all --remove") != 0 || called(calls, "--reload") != 0 {
		t.Errorf("a failed check wrote the permanent configuration, or reloaded: %v", calls)
	}

	// firewalld refuses a command: what was done is undone.
	bad := firewallEntry{raw: "refused"}
	report, _ = node.run(&firewallApply{wanted: []firewallEntry{ceph, dns, api, web, bad}, runtime: withAPI.runtime(), permanent: withAPI.permanent()})
	if !strings.HasPrefix(report.Applied, "error: firewall-cmd") || !reflect.DeepEqual(firewallTexts(report.runtime()), firewallTexts(withAPI.runtime())) {
		t.Errorf("a refused command: %q, running %v", report.Applied, firewallTexts(report.runtime()))
	}

	// Port 6443 is this node's way to the API server: it cannot go, even
	// with the last rule.
	report, _ = node.run(&firewallApply{runtime: withAPI.runtime(), permanent: withAPI.permanent()})
	if report.Applied != firewallCheckFailed || report.status().AppliedHash != firewallHash(withAPI.runtime()) {
		t.Fatalf("removing the API server's port: %+v", report)
	}
}

// firewallScriptLastRuleGoes: the openings go, and the permanent policy. A
// rule that comes later finds the running policy and makes the permanent
// one again, without a reload.
func firewallScriptLastRuleGoes(t *testing.T, web, ceph firewallEntry) {
	t.Helper()
	other := newFwNode(t)
	report, _ := other.run(&firewallApply{wanted: []firewallEntry{web, ceph}})
	report, calls := other.run(&firewallApply{runtime: report.runtime(), permanent: report.permanent()})
	if report.Applied != "ok" || len(report.runtime()) != 0 || report.Permanent || called(calls, "--permanent --delete-policy k4all") != 1 ||
		called(calls, "--reload") != 0 {
		t.Errorf("the last rule gone: %+v\n%v", report, calls)
	}
	report, calls = other.run(&firewallApply{wanted: []firewallEntry{ceph}, runtime: report.runtime(), permanent: report.permanent()})
	if report.Applied != "ok" || !report.Permanent || called(calls, "--reload") != 0 ||
		!reflect.DeepEqual(firewallTexts(report.permanent()), []string{"6789-6790/tcp from 192.168.7.0/24"}) ||
		!reflect.DeepEqual(firewallTexts(report.runtime()), firewallTexts(report.permanent())) {
		t.Errorf("a rule after the last one went: %+v\n%v", report, calls)
	}
}

// The script parses under the shells a node may have as /bin/sh.
func TestFirewallScript_Parses(t *testing.T) {
	script, err := firewallScript("n1", &firewallApply{wanted: []firewallEntry{{ports: "80", protocol: "tcp"}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"sh", "dash", "bash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		file := filepath.Join(t.TempDir(), "fw.sh")
		if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(path, "-n", file).CombinedOutput(); err != nil {
			t.Errorf("%s does not parse the script: %v\n%s", shell, err, out)
		}
	}
	if _, err := firewallScript("n1; reboot", nil, ""); err == nil {
		t.Error("a node name with a command is accepted")
	}
	if _, err := firewallScript("n1", nil, "$(id):6443"); err == nil {
		t.Error("an API server that is no address is accepted")
	}
}

// Before anything, the node checks that it reaches the API server: when it
// does not, nothing changes.
func TestFirewallScript_NothingChangesWithoutTheAPIServer(t *testing.T) {
	node := newFwNode(t)
	if err := os.WriteFile(filepath.Join(node.state, "api-down"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	report, calls := node.run(&firewallApply{wanted: []firewallEntry{{ports: "80", protocol: "tcp"}}})
	if report.Applied != firewallUnchecked || report.Policy || report.Permanent {
		t.Errorf("with the API server down: %+v", report)
	}
	if called(calls, "--new-policy")+called(calls, "--reload")+called(calls, "--add-") != 0 {
		t.Errorf("the firewall changed: %v", calls)
	}
}

// A change that finds another one running on the node changes nothing; the
// lock goes with who holds it. A node that cannot lock changes without.
func TestFirewallScript_OneChangeAtATime(t *testing.T) {
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	node := newFwNode(t)
	web := &firewallApply{wanted: []firewallEntry{{ports: "80", protocol: "tcp"}}}
	held := filepath.Join(node.state, "held")
	other := exec.Command(flock, node.lock(), "sh", "-c", `: >"$0"; exec sleep 60`, held)
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	// flock runs its command as a child, which holds the lock too.
	stop := sync.OnceFunc(func() {
		_ = syscall.Kill(-other.Process.Pid, syscall.SIGKILL)
		_ = other.Wait()
	})
	defer stop()
	for i := 0; ; i++ {
		if _, err := os.Stat(held); err == nil {
			break
		}
		if i > 500 {
			t.Fatal("the lock is not taken")
		}
		time.Sleep(10 * time.Millisecond)
	}
	report, calls := node.run(web)
	if report.Applied != firewallBusy || report.Policy || called(calls, "--new-policy")+called(calls, "--reload")+called(calls, "--add-") != 0 {
		t.Errorf("while another change runs: %+v\n%v", report, calls)
	}
	if report, _ := node.run(nil); report.Applied != "" || !report.Running {
		t.Errorf("a read while a change runs: %+v", report)
	}
	stop()
	if report, _ := node.run(web); report.Applied != firewallApplied {
		t.Errorf("once it ended: %+v", report)
	}

	node = newFwNode(t)
	if err := os.Mkdir(node.lock(), 0o700); err != nil {
		t.Fatal(err)
	}
	if report, _ := node.run(web); report.Applied != firewallApplied {
		t.Errorf("a node that cannot lock: %+v", report)
	}
}

// The one reload, that brings the new policy to the running firewall,
// happens only when it drops nothing: a running firewall with changes its
// permanent configuration lacks stays as it is. The zones' interfaces,
// which a reload keeps, and a permanent policy k4all are no such change.
func TestFirewallScript_TheReloadDropsNothing(t *testing.T) {
	node := newFwNode(t)
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(node.state, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	web := []firewallEntry{{ports: "80", protocol: "tcp"}}
	write("zone-runtime", "8080/tcp\n")
	report, calls := node.run(&firewallApply{wanted: web})
	if report.Applied != firewallUnsaved || report.Policy || report.Permanent ||
		called(calls, "--new-policy")+called(calls, "--reload")+called(calls, "--add-") != 0 {
		t.Fatalf("a running-only opening: %+v\n%v", report, calls)
	}

	// Saved, it is no longer in the way; a permanent policy k4all left by
	// an earlier run is used as it is.
	write("zone-permanent", "8080/tcp\n")
	if err := os.MkdirAll(filepath.Join(node.state, "permanent", "k4all"), 0o700); err != nil {
		t.Fatal(err)
	}
	write("permanent/k4all/ports", "")
	write("permanent/k4all/rules", "")
	report, calls = node.run(&firewallApply{wanted: web})
	if report.Applied != firewallApplied || called(calls, "--reload") != 1 || called(calls, "--new-policy") != 0 {
		t.Errorf("saved: %+v\n%v", report, calls)
	}
}

// A first change whose reload cuts the node off is taken back: the
// openings, and the permanent policy it made; the running firewall keeps
// the policy, empty, which changes nothing.
func TestFirewallScript_AFirstChangeThatCutsTheNodeOff(t *testing.T) {
	node := newFwNode(t)
	if err := os.WriteFile(filepath.Join(node.state, "reload-cuts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	report, calls := node.run(&firewallApply{wanted: []firewallEntry{{ports: "80", protocol: "tcp"}}})
	if report.Applied != firewallCheckFailed || report.Permanent || len(report.runtime()) != 0 {
		t.Errorf("a first change that cuts the node off: %+v\n%v", report, calls)
	}
	if called(calls, "--permanent --delete-policy k4all") != 1 || called(calls, "--permanent --policy k4all --add-port") != 0 {
		t.Errorf("calls: %v", calls)
	}
}

// Each way a change can end says, on the rule's node, what happened.
func TestApplyFailure(t *testing.T) {
	for applied, want := range map[string]string{
		firewallApplied:           "",
		"":                        "",
		firewallCheckFailed:       "no longer reached the API server: the change was taken back",
		firewallUnchecked:         "did not reach the API server before the change",
		firewallUnsaved:           "make them permanent (firewall-cmd --runtime-to-permanent) or drop them",
		firewallBusy:              "another change of the node's firewall was still running: nothing was changed",
		"error: firewall-cmd ...": "firewalld refused the change, which was taken back: firewall-cmd ...",
	} {
		got := applyFailure(firewallReport{Applied: applied})
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%q: %q, want %q", applied, got, want)
		}
	}
}
