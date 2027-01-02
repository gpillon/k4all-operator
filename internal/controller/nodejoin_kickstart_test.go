package controller

import (
	"bytes"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

const (
	testDiskPath = "/dev/disk/by-id/ata-EXAMPLE_1234"
	testImage    = "ghcr.io/gpillon/k4all-bootc@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testToken    = "abcdef.0123456789abcdef"
	testPassword = "$6$examplesalt$xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
)

func testMachine() *k4allv1alpha1.NodeJoinHost {
	return &k4allv1alpha1.NodeJoinHost{Host: "machine-1", Start: "0011223344556677", Name: "worker-7",
		Disk: k4allv1alpha1.NodeJoinDisk{Path: testDiskPath, Serial: "EXAMPLE 1234", Size: resource.MustParse("500107862016")},
		User: k4allv1alpha1.NodeProfileUser{SSHKeys: []string{testSSHKey}}}
}

func fixedNetwork() *k4allv1alpha1.NodeProfileNetwork {
	return &k4allv1alpha1.NodeProfileNetwork{Address: "192.0.2.20/24", Gateway: "192.0.2.1", DNS: []string{"192.0.2.1", "192.0.2.2"}}
}

func testKickstart(m *k4allv1alpha1.NodeJoinHost, card string) ([]byte, error) {
	return testRoleKickstart("worker", "", m, card)
}

func testRoleKickstart(role, certificateKey string, m *k4allv1alpha1.NodeJoinHost, card string) ([]byte, error) {
	target := joinTarget{endpoint: "192.0.2.10:6443", caHashes: []string{"sha256:" + strings.Repeat("a", 64)}}
	return machineKickstart("new-worker", role, m, testImage, card, target, testToken, certificateKey, time.Date(2030, 1, 31, 12, 0, 0, 0, time.UTC))
}

// UPDATE_GOLDEN=1 writes the files anew: read the difference, each line of
// it runs on a machine whose disk is erased.
func TestMachineKickstart_Golden(t *testing.T) {
	static := testMachine()
	static.Name, static.Network = "", fixedNetwork()
	static.User = k4allv1alpha1.NodeProfileUser{PasswordHash: testPassword, SSHKeys: []string{testSSHKey, testSSHKey + " 2"}}
	for name, tc := range map[string]struct {
		m    *k4allv1alpha1.NodeJoinHost
		card string
	}{"dhcp": {testMachine(), "link"}, "static": {static, "52:54:00:12:34:56"}} {
		got, err := testKickstart(tc.m, tc.card)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join("testdata", "machine-kickstart", name+".ks")
		if os.Getenv("UPDATE_GOLDEN") != "" {
			if err := os.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s:\n%s", name, got)
		}
		for _, word := range []string{"@CLOISTER_URL@", "@CLOISTER_CA@", "@CLOISTER_TOKEN@"} {
			if bytes.Count(got, []byte(word)) != 1 {
				t.Errorf("%s: %d times %s", name, bytes.Count(got, []byte(word)), word)
			}
		}
		if strings.Contains(string(got), "--plaintext") || strings.Contains(string(got), "password=core") {
			t.Errorf("%s: a plain password", name)
		}
	}
}

// A control plane has the kickstart of a worker, with its role and the key.
func TestMachineKickstart_Control(t *testing.T) {
	key := strings.Repeat("0123456789abcdef", 4)
	worker, err := testKickstart(testMachine(), "link")
	if err != nil {
		t.Fatal(err)
	}
	got, err := testRoleKickstart("control", key, testMachine(), "link")
	if err != nil {
		t.Fatal(err)
	}
	const end = `      "expiresAt": `
	want := strings.NewReplacer("--role=worker", "--role=control", end, `      "certificateKey": "`+key+`",`+"\n"+end).Replace(string(worker))
	if string(got) != want {
		t.Errorf("a control plane:\n%s", got)
	}
	for _, wrong := range [][2]string{{"control", ""}, {"worker", key}, {"control", key[1:]}, {"control", key + "\n"}, {"control", strings.ToUpper(key)},
		{"control", `"` + key[1:]}, {"bootstrap", key}, {"", ""}} {
		if _, err := testRoleKickstart(wrong[0], wrong[1], testMachine(), "link"); err == nil || strings.Contains(err.Error(), key[1:]) {
			t.Errorf("the role %q with a key of %d characters: %v", wrong[0], len(wrong[1]), err)
		}
	}
}

// What a person typed never adds a line to the kickstart, also when the CRD
// let it through.
func TestMachineKickstart_RefusesWhatIsNoValue(t *testing.T) {
	const more = "\nclearpart --all"
	for name, change := range map[string]func(*k4allv1alpha1.NodeJoinHost){
		"name with a line":       func(m *k4allv1alpha1.NodeJoinHost) { m.Name = "worker-7" + more },
		"name with a last line":  func(m *k4allv1alpha1.NodeJoinHost) { m.Name = "worker-7\n" },
		"name with a quote":      func(m *k4allv1alpha1.NodeJoinHost) { m.Name = `worker"7` },
		"name with an option":    func(m *k4allv1alpha1.NodeJoinHost) { m.Name = "worker-7 --device=x" },
		"disk with a line":       func(m *k4allv1alpha1.NodeJoinHost) { m.Disk.Path += more },
		"disk with a quote":      func(m *k4allv1alpha1.NodeJoinHost) { m.Disk.Path += "'; reboot; '" },
		"disk with a second one": func(m *k4allv1alpha1.NodeJoinHost) { m.Disk.Path += ",sdb" },
		"disk with a pattern":    func(m *k4allv1alpha1.NodeJoinHost) { m.Disk.Path = "/dev/disk/by-id/ata-*" },
		"disk by its short name": func(m *k4allv1alpha1.NodeJoinHost) { m.Disk.Path = "/dev/sda" },
		"no size":                func(m *k4allv1alpha1.NodeJoinHost) { m.Disk.Size = resource.Quantity{} },
		"key with a line":        func(m *k4allv1alpha1.NodeJoinHost) { m.User.SSHKeys[0] += more },
		"key with a quote":       func(m *k4allv1alpha1.NodeJoinHost) { m.User.SSHKeys[0] += `" --x="` },
		"key with a backslash":   func(m *k4allv1alpha1.NodeJoinHost) { m.User.SSHKeys[0] += `\` },
		"key with Cloister's token": func(m *k4allv1alpha1.NodeJoinHost) {
			m.User.SSHKeys[0] = strings.Replace(testSSHKey, "admin@example", "@CLOISTER_TOKEN@", 1)
		},
		"password with a line":   func(m *k4allv1alpha1.NodeJoinHost) { m.User.PasswordHash = testPassword + more },
		"a plain password":       func(m *k4allv1alpha1.NodeJoinHost) { m.User.PasswordHash = "core" },
		"no login":               func(m *k4allv1alpha1.NodeJoinHost) { m.User.SSHKeys = nil },
		"address with a line":    func(m *k4allv1alpha1.NodeJoinHost) { m.Network.Address += more },
		"address with an option": func(m *k4allv1alpha1.NodeJoinHost) { m.Network.Address = "192.0.2.20 --x/24" },
		"gateway with a line":    func(m *k4allv1alpha1.NodeJoinHost) { m.Network.Gateway += more },
		"DNS server with a line": func(m *k4allv1alpha1.NodeJoinHost) { m.Network.DNS[0] += more },
	} {
		m := testMachine()
		m.Network = fixedNetwork()
		change(m)
		if got, err := testKickstart(m, "eno1"); err == nil {
			t.Errorf("%s: no error, and the kickstart has %d bytes", name, len(got))
		} else if strings.ContainsAny(err.Error(), "\n") {
			t.Errorf("%s: the message has the value: %v", name, err)
		} else {
			forAPerson(t, err.Error())
		}
	}
	// The name of the card can come from the machine.
	for _, card := range []string{"", "eno1" + more, "eno1 --x", `eno"1`, "@CLOISTER_TOKEN@"} {
		if _, err := testKickstart(testMachine(), card); err == nil {
			t.Errorf("the card %q: no error", card)
		}
		if _, err := installerNetwork(fixedNetwork(), card); err == nil {
			t.Errorf("the card %q for the kernel: no error", card)
		}
	}
}

func TestInstallerNetwork(t *testing.T) {
	got, err := installerNetwork(fixedNetwork(), "eno1")
	if want := "[ip=192.0.2.20::192.0.2.1:255.255.255.0::eno1:none nameserver=192.0.2.1 nameserver=192.0.2.2]"; err != nil || fmt.Sprint(got) != want {
		t.Errorf("%v %v, want %s", got, err, want)
	}
	if got, err := installerNetwork(nil, ""); err != nil || got != nil {
		t.Errorf("DHCP: %v %v", got, err)
	}
}

// kickstartSection is the script of one section of a kickstart.
func kickstartSection(t *testing.T, kickstart, head string) string {
	t.Helper()
	_, rest, ok := strings.Cut(kickstart, "\n"+head)
	if !ok {
		t.Fatalf("no section %s", head)
	}
	_, rest, _ = strings.Cut(rest, "\n")
	script, _, _ := strings.Cut(rest, "\n%end\n")
	return script + "\n"
}

// installerLab runs the scripts of the kickstart as the installer does, in a
// folder of its own: every path outside of it is replaced, and each command
// that asks the machine or the network is a stand-in.
type installerLab struct {
	t   *testing.T
	dir string
	ks  string
	env []string
}

func newInstallerLab(t *testing.T) *installerLab {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash here")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3 here")
	}
	ks, err := testKickstart(testMachine(), "link")
	if err != nil {
		t.Fatal(err)
	}
	l := &installerLab{t: t, dir: t.TempDir()}
	l.ks = strings.NewReplacer("/tmp/", l.dir+"/", "/sys/class/tty/console/active", l.dir+"/consoles", "'"+testDiskPath+"'", l.dir+"/disk",
		"/usr/share/anaconda/addons/com_k4all_installer", l.dir, "/sys/block/", l.dir+"/block/", "[ -b ", "[ -e ", "real#/dev/", "real#"+l.dir+"/", "-lt 155", "-lt $LIMIT", "-ge 60", "-ge $REGISTRYLIMIT",
		"@CLOISTER_CA@", "Q0EK", "@CLOISTER_TOKEN@", "ONETIME", "@CLOISTER_URL@", "https://192.0.2.5:30443").Replace(string(ks))
	l.write("disk", "")
	l.write("consoles", "")
	l.write("answers", "200\n")
	l.write("registry", "401\n")
	l.write("layout", "ignoredisk --only-use=disk\nclearpart --all --drives=disk\npart / --ondisk=disk\n")
	for name, script := range map[string]string{
		// Each call takes the next answer of Cloister, or of the registry; the
		// last one stays.
		"curl": `for a; do url=$a; done
if [ "$url" = https://ghcr.io/v2/ ]; then
  from=$LAB/registry
  case "$*" in *k4all-auth*) echo "the token for the registry" >> $LAB/said ;; esac
else
  from=$LAB/answers
  case " $* " in *" -H @$LAB/k4all-auth "*) ;; *) echo "no token" >> $LAB/said ;; esac
  echo "${url##*/v1/} $(/usr/bin/cat)" >> $LAB/said
fi
/usr/bin/head -n 1 $from | /usr/bin/tr -d '\n'
[ "$(/usr/bin/wc -l < $from)" -le 1 ] || /usr/bin/sed -i 1d $from`,
		// The loop of the progress goes round once for each file round, a
		// second try does not wait.
		"sleep":      `[ "$1" != 30 ] || /usr/bin/rm $LAB/round 2> /dev/null`,
		"df":         `printf ' Used\n %s\n' "$MIB"`,
		"udevadm":    `[ "$1" != info ] || echo "${UDEV-ID_SERIAL_SHORT=EXAMPLE 1234}"`,
		"blockdev":   `echo "${SIZE:-500107862016}"`,
		"mountpoint": `[ -n "${MIB:-}" ]`,
		"python3": `[ "$1" != -c ] || exec ` + python + ` "$@"
echo "python3 ${1##*/} $(/usr/bin/tr '\n' '|' < $LAB/said)" >> $LAB/ran
[ "${1##*/}" = storage_layout.py ] || exit 0
[ -z "${NOLAYOUT:-}" ] || { echo "k4all storage layout: $NOLAYOUT" >&2; exit 1; }
/usr/bin/cp $LAB/layout "$3"`,
	} {
		l.write("bin/"+name, "#!"+bash+"\n"+script+"\n")
	}
	// The rest of what the scripts call. The system of the installer has these
	// (install.img of k4all v2.8.0), and has no base64, timeout, xxd or clear.
	for _, name := range []string{"awk", "bash", "cat", "cut", "grep", "readlink", "rm", "sed", "tail", "tr"} {
		path, err := exec.LookPath(name)
		if err == nil {
			err = os.Symlink(path, filepath.Join(l.dir, "bin", name))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	l.env = []string{"LAB=" + l.dir, "LIMIT=155", "REGISTRYLIMIT=60", "HOME=" + l.dir, "PATH=" + l.dir + "/bin"}
	return l
}

func (l *installerLab) write(name, text string) {
	l.t.Helper()
	path := filepath.Join(l.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil { //nolint:gosec // the stand-ins run
		l.t.Fatal(err)
	}
}

func (l *installerLab) read(name string) string {
	raw, _ := os.ReadFile(filepath.Join(l.dir, name))
	return string(raw)
}

// run runs a section, and tells whether it ended well.
func (l *installerLab) run(head string, env ...string) bool {
	l.t.Helper()
	cmd := exec.Command("bash", "--noprofile", "--norc", "-c", kickstartSection(l.t, l.ks, head))
	cmd.Dir, cmd.Env = l.dir, append(append([]string{}, l.env...), env...)
	out, err := cmd.CombinedOutput()
	l.t.Logf("%s: %v\n%s", head, err, out)
	return err == nil
}

const preSection, onErrorSection, writtenSection = "%pre ", "%onerror ", "%post --nochroot "

func TestMachineKickstart_WritesOnlyAfterCloisterSaidYes(t *testing.T) {
	l := newInstallerLab(t)
	l.write("answers", "000\n503\n200\n")
	if !l.run(preSection) {
		t.Fatal("the first script failed")
	}
	if got, want := l.read("k4all-disk.ks"), "clearpart --all --drives=disk\npart / --ondisk=disk\n"; got != want {
		t.Errorf("the layout: %q, want %q", got, want)
	}
	if got := l.read("ran"); got != "python3 storage_layout.py "+strings.Repeat("started The installer runs.|", 3)+"\n" {
		t.Errorf("the layout was made before the answer 200: %q", got)
	}

	for name, tc := range map[string]struct {
		answers, layout, says string
		serial                string // in base64
		env                   []string
		noDisk                bool
	}{
		"the approval ended":        {answers: "409\n", says: "answer 409"},
		"a yes that is none":        {answers: "204\n", says: "answer 204"},
		"no answer":                 {answers: "000\n", env: []string{"LIMIT=0"}, says: "answer 000"},
		"the disk is away":          {noDisk: true, says: "is not in this machine"},
		"another size":              {env: []string{"SIZE=4096"}, says: "has 4096 bytes"},
		"another serial number":     {env: []string{"UDEV=ID_SCSI_SERIAL=OTHER\nID_SERIAL_SHORT=0x5"}, says: "has the serial number OTHER or 0x5 and not EXAMPLE 1234"},
		"a part of the serial":      {env: []string{"UDEV=ID_SERIAL_SHORT=EXAMPLE 12345"}, says: "not the disk of the request"},
		"the serial somewhere else": {env: []string{"UDEV=ID_SERIAL=EXAMPLE 1234"}, says: "not the disk of the request"},
		"no serial number":          {env: []string{"UDEV="}, says: "not the disk of the request"},
		"a serial nobody can read":  {serial: "?", says: "The serial number of the disk cannot be read"},
		"no layout":                 {env: []string{"NOLAYOUT=too small"}, says: "too small"},
		"vg_data on another disk":   {layout: "ignoredisk --only-use=disk,sdb\nclearpart --all --drives=disk\n", says: "vg_data"},
		"a layout for another disk": {layout: "ignoredisk --only-use=disk2\nclearpart --all --drives=disk2\n", says: "vg_data"},
	} {
		l := newInstallerLab(t)
		// A file of an earlier try does not count either.
		l.write("k4all-disk.ks", "clearpart --all\n")
		if tc.answers != "" {
			l.write("answers", tc.answers)
		}
		if tc.layout != "" {
			l.write("layout", tc.layout)
		}
		if tc.serial != "" {
			l.ks = strings.Replace(l.ks, "RVhBTVBMRSAxMjM0", tc.serial, 1)
		}
		if tc.noDisk {
			_ = os.Remove(filepath.Join(l.dir, "disk"))
		}
		if l.run(preSection, tc.env...) {
			t.Errorf("%s: %%pre ended well", name)
		}
		if _, err := os.Stat(filepath.Join(l.dir, "k4all-disk.ks")); !os.IsNotExist(err) {
			t.Errorf("%s: the installer can go on: %v", name, err)
		}
		if said := l.read("said"); !strings.Contains(said, "failed ") || !strings.Contains(said, tc.says) || !strings.Contains(said, "Nothing was erased.") {
			t.Errorf("%s: said %q, want %q", name, said, tc.says)
		}
	}
}

// The registry is asked before Cloister, and its answers that are no yes or a
// login are tried again.
func TestMachineKickstart_RegistryBeforeTheDisk(t *testing.T) {
	for name, tc := range map[string]struct {
		answers string
		good    bool
	}{
		"a login":            {answers: "401\n", good: true},
		"no login":           {answers: "200\n", good: true},
		"after some tries":   {answers: "000\n503\n401\n", good: true},
		"no answer":          {answers: "000\n"},
		"another page":       {answers: "302\n"},
		"refused on the way": {answers: "403\n"},
		"an ill registry":    {answers: "503\n"},
	} {
		l := newInstallerLab(t)
		l.write("k4all-disk.ks", "clearpart --all\n") // of an earlier try
		l.write("registry", tc.answers)
		limit := "REGISTRYLIMIT=0"
		if tc.good {
			limit = "REGISTRYLIMIT=60"
		}
		if got := l.run(preSection, limit); got != tc.good {
			t.Errorf("%s: %%pre ended well: %t", name, got)
		}
		said := l.read("said")
		if strings.Contains(said, "the token for the registry") {
			t.Errorf("%s: the registry got the token of Cloister", name)
		}
		if tc.good {
			if l.read("k4all-disk.ks") != "clearpart --all --drives=disk\npart / --ondisk=disk\n" {
				t.Errorf("%s: no layout: %q", name, said)
			}
			continue
		}
		if want := "failed This machine cannot reach the registry ghcr.io, which has the system for its disk (answer " + strings.TrimSpace(tc.answers) + ")."; !strings.HasPrefix(said, want) ||
			!strings.HasSuffix(said, "Nothing was erased.\n") || l.read("ran") != "" {
			t.Errorf("%s: said %q, want first %q; ran %q", name, said, want, l.read("ran"))
		}
		if _, err := os.Stat(filepath.Join(l.dir, "k4all-disk.ks")); !os.IsNotExist(err) {
			t.Errorf("%s: the installer can go on: %v", name, err)
		}
	}
}

// The same with the real curl, and a registry that listens here.
func TestMachineKickstart_AsksARegistry(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("no curl here")
	}
	var answer atomic.Int32
	asked := make(chan string, 10)
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.Method + " " + r.URL.Path + r.Header.Get("Authorization")
		w.WriteHeader(int(answer.Load()))
	}))
	defer registry.Close()
	silent, err := net.Listen("tcp", "127.0.0.1:0") // it takes the connection, and says nothing
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	gone, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = gone.Close()
	here := strings.TrimPrefix(registry.URL, "https://")
	for name, tc := range map[string]struct {
		host   string
		answer int32
		says   string // "" when the installation goes on
	}{
		"200":                     {host: here, answer: http.StatusOK},
		"401":                     {host: here, answer: http.StatusUnauthorized},
		"404":                     {host: here, answer: http.StatusNotFound, says: "(answer 404)"},
		"nothing":                 {host: silent.Addr().String(), says: "(answer 000, curl: (28) "},
		"nobody listens":          {host: gone.Addr().String(), says: "(answer 000, curl: (7) "},
		"a name without a server": {host: "registry.invalid", says: "(answer 000, curl: ("},
	} {
		l := newInstallerLab(t)
		l.write("ca.crt", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: registry.Certificate().Raw})))
		l.write("bin/cloister", l.read("bin/curl"))
		l.write("bin/curl", `#!/bin/bash
case "$*" in *"/v2/") exec `+curl+` --noproxy '*' --cacert $LAB/ca.crt "$@" ;; esac
exec cloister "$@"
`)
		l.ks = strings.NewReplacer("registry='ghcr.io'", "registry='"+tc.host+"'", `--max-time 20 "https://$registry`, `--max-time 2 "https://$registry`).Replace(l.ks)
		answer.Store(tc.answer)
		good := l.run(preSection, "REGISTRYLIMIT=0")
		if good != (tc.says == "") || !strings.Contains(l.read("said"), tc.says) {
			t.Errorf("%s: %%pre ended well: %t, said %q, want %q", name, good, l.read("said"), tc.says)
		}
		if layout := l.read("k4all-disk.ks"); (layout != "") != good {
			t.Errorf("%s: the layout %q", name, layout)
		}
		if tc.answer != 0 {
			if got := <-asked; got != "GET /v2/" || len(asked) > 0 {
				t.Errorf("%s: the registry was asked %q, and %d times more", name, got, len(asked))
			}
		}
	}
}

func TestRegistryOf(t *testing.T) {
	for image, want := range map[string]string{
		testImage: "ghcr.io",
		"mirror.example:5000/k4all/k4all-bootc@sha256:" + strings.Repeat("a", 64): "mirror.example:5000",
		"docker.io/k4all/k4all-bootc@sha256:" + strings.Repeat("a", 64):           "registry-1.docker.io",
	} {
		if got := registryOf(image); got != want {
			t.Errorf("%s: %q, want %q", image, got, want)
		}
	}
}

// The live system of Cloister and the installer read the serial number of a
// disk from the same places, and udev fills not always the same ones.
func TestMachineKickstart_SerialNumberOfTheDisk(t *testing.T) {
	for name, change := range map[string]func(*installerLab) []string{
		"udev": func(*installerLab) []string { return nil },
		"udev, scsi": func(*installerLab) []string {
			return []string{"UDEV=ID_SERIAL_SHORT=5000c500\nID_SCSI_SERIAL= EXAMPLE 1234 "}
		},
		"virtio": func(l *installerLab) []string { l.write("block/disk/serial", "EXAMPLE 1234"); return []string{"UDEV="} },
		"NVMe": func(l *installerLab) []string {
			l.write("block/disk/device/serial", "EXAMPLE 1234   \n")
			return []string{"UDEV="}
		},
		"none to have": func(l *installerLab) []string {
			l.ks = strings.Replace(l.ks, "RVhBTVBMRSAxMjM0", "", 1)
			return []string{"UDEV="}
		},
	} {
		l := newInstallerLab(t)
		if !l.run(preSection, change(l)...) || l.read("k4all-disk.ks") == "" {
			t.Errorf("%s: refused: %s", name, l.read("said"))
		}
	}
	// It comes from the machine, and no shell reads it.
	m := testMachine()
	m.Disk.Serial = `$(touch x)'"; reboot #`
	if ks, err := testKickstart(m, "link"); err != nil || strings.Contains(string(ks), "reboot #") {
		t.Errorf("a serial number with signs of a shell: %v", err)
	}
	m.Disk.Serial = "A\nB"
	if _, err := testKickstart(m, "link"); err == nil {
		t.Error("a serial number of two lines")
	}
}

// Cloister fills its address in. It stands between single quotes, once.
func TestMachineKickstart_QuotesCloistersWords(t *testing.T) {
	ks, err := testKickstart(testMachine(), "link")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"\nurl='@CLOISTER_URL@'\n", "<<< '@CLOISTER_CA@'\n", "\necho 'Authorization: Bearer @CLOISTER_TOKEN@'"} {
		if !strings.Contains(string(ks), want) {
			t.Errorf("no %q", want)
		}
	}
}

// The size of k4all on the disk right after its installation was 4410 MiB.
func TestMachineKickstart_Progress(t *testing.T) {
	for mib, want := range map[string]string{
		"":     "progress?percent=5 The installer prepares the disk.",
		"2200": "progress?percent=50 The system is written to the disk: 2200 MiB.",
		"4410": "progress?percent=85 The system is written to the disk: 4410 MiB.",
		"9000": "progress?percent=85 The system is written to the disk: 9000 MiB.",
	} {
		l := newInstallerLab(t)
		l.write("round", "")
		if !l.run(preSection, "MIB="+mib) {
			t.Fatal("the first script failed")
		}
		for i := 0; i < 100 && !strings.Contains(l.read("said"), "progress"); i++ {
			time.Sleep(50 * time.Millisecond)
		}
		if said := l.read("said"); !strings.Contains(said, want) {
			t.Errorf("%s MiB: said %q, want %q", mib, said, want)
		}
	}
}

func TestMachineKickstart_Reports(t *testing.T) {
	l := newInstallerLab(t)
	if !l.run(preSection) {
		t.Fatal("the first script failed")
	}
	l.write("said", "")
	l.write("anaconda.log", "10:00 INF fine\n10:01 ERR storage: token "+testToken+" and "+testPassword+" in a line\n")
	l.run(onErrorSection)
	if said := l.read("said"); !strings.HasPrefix(said, "failed The installer stopped, and the disk can be partly written.") ||
		!strings.Contains(said, "ERR storage: token (hidden) and (hidden) in a line") || strings.Contains(said, "no token") {
		t.Errorf("%%onerror: %q", said)
	}
	// The key of the certificates too, also when the message was cut in the middle of it.
	key := strings.Repeat("0123456789abcdef", 4)
	for _, before := range []int{0, 800 - 40 - len("10:01 ERR ")} {
		l.write("said", "")
		l.write("anaconda.log", "10:01 ERR "+strings.Repeat("x", before)+key+" in a line\n")
		l.run(onErrorSection)
		if said := l.read("said"); strings.Contains(said, key[:16]) || !strings.Contains(said, "(hidden)") {
			t.Errorf("the key after %d characters: %q", before, said)
		}
	}
	for log, want := range map[string]string{
		// As the installer of k4all v2.8.0 wrote it when it could not fetch the image.
		`11:53:20,101 ERR storage: something before
11:53:54,633 ERR ui.tui: The following error occurred while installing the payload.

The command 'ostree container image deploy' exited with the code 1:
error: Performing deployment: manifest unknown

11:53:54,649 DBG ui.tui: The installation has finished.
11:53:54,662 CRT exception: Traceback (most recent call last):

  File "handler.py", line 133, in _signal_callback
RuntimeError: x
`: "partly written. 11:53:54,633 ERR ui.tui: The following error occurred while installing the payload. " +
			"The command 'ostree container image deploy' exited with the code 1: error: Performing deployment: manifest unknown\n",
		"11:53:54,662 CRT exception: Traceback (most recent call last):\n  File \"x.py\", line 1\nValueError: no disk\n": "partly written. ValueError: no disk\n",
		"11:53:54,649 DBG ui.tui: The installation has finished.\n":                                                      "partly written. Look at the screen of the machine.\n",
	} {
		l.write("said", "")
		l.write("anaconda.log", log)
		l.run(onErrorSection)
		if said := l.read("said"); !strings.HasSuffix(said, want) {
			t.Errorf("%%onerror: %q, want %q", said, want)
		}
	}
	l.write("said", "")
	l.write("answers", "503\n200\n")
	if !l.run(writtenSection) || l.read("said") != strings.Repeat("written The disk is written.\n", 2) {
		t.Errorf("the last %%post: %q", l.read("said"))
	}
}
