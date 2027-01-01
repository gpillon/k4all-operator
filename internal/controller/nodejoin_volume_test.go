package controller

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

const testSSHKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleExampleExampleExampleExampleExample01 admin@example"

func testProfile() *k4allv1alpha1.NodeProfile {
	return &k4allv1alpha1.NodeProfile{Name: "worker-7", Disk: "/dev/disk/by-id/ata-EXAMPLE_1234",
		Network: &k4allv1alpha1.NodeProfileNetwork{Interface: "52:54:00:12:34:56", Address: "192.0.2.20/24",
			Gateway: "192.0.2.1", DNS: []string{"192.0.2.1"}},
		User: k4allv1alpha1.NodeProfileUser{SSHKeys: []string{testSSHKey}}}
}

// The files in testdata/join-volume are also in k4all, whose installer reads
// them (k4all-anaconda-addon/tests/fixtures/join-volume): change both.
func TestJoinVolume_FileIsWhatTheInstallerReads(t *testing.T) {
	target := joinTarget{endpoint: "192.0.2.10:6443", caHashes: []string{"sha256:" + strings.Repeat("a", 64)}}
	expires := time.Date(2030, 1, 31, 12, 0, 0, 0, time.UTC)
	control := &k4allv1alpha1.NodeProfile{Disk: "/dev/sda",
		User: k4allv1alpha1.NodeProfileUser{PasswordHash: "$6$examplesalt$" + strings.Repeat("x", 86)}}
	for name, tc := range map[string]struct {
		profile *k4allv1alpha1.NodeProfile
		key     string
	}{"worker": {testProfile(), ""}, "control": {control, strings.Repeat("c", 64)}} {
		spec := k4allv1alpha1.NodeJoinRequestSpec{Role: name, Form: k4allv1alpha1.NodeJoinProfile, Profile: tc.profile}
		got, err := joinVolumeFile(spec, "v2.8.6", target, "abcdef.0123456789abcdef", tc.key, expires)
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(filepath.Join("testdata", "join-volume", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s:\n%s\nwant:\n%s", name, got, want)
		}
	}
}

// readJoinVolume finds the file as a reader of ISO 9660 does.
func readJoinVolume(t *testing.T, image []byte) []byte {
	t.Helper()
	d := image[16*isoSector:]
	if string(d[1:6]) != "CD001" || strings.TrimSpace(string(d[40:72])) != "K4ALLNODE" {
		t.Fatalf("no volume K4ALLNODE: %q", d[:72])
	}
	if size := int(binary.LittleEndian.Uint32(d[80:])) * isoSector; size != len(image) || len(image)%512 != 0 {
		t.Errorf("the image has %d bytes and says %d", len(image), size)
	}
	root := image[int(binary.LittleEndian.Uint32(d[158:]))*isoSector:]
	for at := 0; root[at] != 0; at += int(root[at]) {
		record := root[at : at+int(root[at])]
		if name := string(record[33 : 33+int(record[32])]); name == "NODE.JSON;1" {
			start, size := int(binary.LittleEndian.Uint32(record[2:]))*isoSector, int(binary.LittleEndian.Uint32(record[10:]))
			return image[start : start+size]
		}
	}
	t.Fatal("no NODE.JSON on the volume")
	return nil
}

func TestJoinVolume_Image(t *testing.T) {
	for _, size := range []int{1, isoSector, 40 * isoSector, 40*isoSector + 1} {
		file := bytes.Repeat([]byte("x"), size)
		image := joinVolumeImage(file, time.Date(2030, 1, 31, 12, 0, 0, 0, time.UTC))
		if !bytes.Equal(readJoinVolume(t, image), file) {
			t.Errorf("a file of %d bytes comes back changed", size)
		}
		if len(image) < 64*1024 {
			t.Errorf("%d bytes: too small for a disk", len(image))
		}
	}
	blkid, err := exec.LookPath("blkid")
	if err != nil {
		t.Skip("no blkid here")
	}
	path := filepath.Join(t.TempDir(), "k4allnode.iso")
	if err := os.WriteFile(path, joinVolumeImage([]byte("{}\n"), time.Now()), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(blkid, "-p", "-o", "export", path).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "LABEL=K4ALLNODE\n") || !strings.Contains(string(out), "TYPE=iso9660\n") {
		t.Errorf("blkid: %v\n%s", err, out)
	}
}

func TestNodeJoinRequest_ProfileSpec(t *testing.T) {
	lab := newJoinLab(t)
	for name, tc := range map[string]struct {
		change func(*k4allv1alpha1.NodeJoinRequestSpec)
		good   bool
	}{
		"good":                 {func(*k4allv1alpha1.NodeJoinRequestSpec) {}, true},
		"dhcp-and-no-name":     {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Profile.Network, s.Profile.Name = nil, "" }, true},
		"no-profile":           {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Profile = nil }, false},
		"profile-with-command": {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Form = k4allv1alpha1.NodeJoinCommand }, false},
		"no-disk":              {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Profile.Disk = "" }, false},
		"a-short-disk":         {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Profile.Disk = "sda" }, false},
		"a-line-in-the-disk":   {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Profile.Disk = "/dev/sda\nrootpw x" }, false},
		"no-login":             {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Profile.User = k4allv1alpha1.NodeProfileUser{} }, false},
		"a-quote-in-a-key": {func(s *k4allv1alpha1.NodeJoinRequestSpec) {
			s.Profile.User.SSHKeys = []string{testSSHKey + `" --x`}
		}, false},
		"a-password": {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Profile.User.PasswordHash = "secret" }, false},
		"a-bad-name": {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Profile.Name = "Worker_7" }, false},
		"a-bad-card": {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Profile.Network.Interface = "ens18 --x" }, false},
	} {
		join := &k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: "profile-" + name},
			Spec: k4allv1alpha1.NodeJoinRequestSpec{Role: "worker", Form: k4allv1alpha1.NodeJoinProfile, Profile: testProfile()}}
		tc.change(&join.Spec)
		if err := lab.c.Create(context.Background(), join); (err == nil) != tc.good {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckProfile(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*k4allv1alpha1.NodeProfile)
		says   string
	}{
		"good":              {func(*k4allv1alpha1.NodeProfile) {}, ""},
		"only a card":       {func(p *k4allv1alpha1.NodeProfile) { p.Network = &k4allv1alpha1.NodeProfileNetwork{Interface: "ens18"} }, ""},
		"a way up":          {func(p *k4allv1alpha1.NodeProfile) { p.Disk = "/dev/../etc" }, "disk"},
		"localhost":         {func(p *k4allv1alpha1.NodeProfile) { p.Name = "localhost.localdomain" }, "name"},
		"no prefix":         {func(p *k4allv1alpha1.NodeProfile) { p.Network.Address = "192.0.2.20" }, "address"},
		"the network's own": {func(p *k4allv1alpha1.NodeProfile) { p.Network.Address = "192.0.2.0/24" }, "address"},
		"the broadcast":     {func(p *k4allv1alpha1.NodeProfile) { p.Network.Address = "192.0.2.255/24" }, "address"},
		"a gateway for all": {func(p *k4allv1alpha1.NodeProfile) { p.Network.Gateway = "192.0.2.255" }, "gateway"},
		"no address":        {func(p *k4allv1alpha1.NodeProfile) { p.Network.Address = "" }, "address"},
		"IPv6":              {func(p *k4allv1alpha1.NodeProfile) { p.Network.Address = "2001:db8::2/64" }, "address"},
		"no gateway":        {func(p *k4allv1alpha1.NodeProfile) { p.Network.Gateway = "" }, "gateway"},
		"a gateway outside": {func(p *k4allv1alpha1.NodeProfile) { p.Network.Gateway = "198.51.100.1" }, "gateway"},
		"itself":            {func(p *k4allv1alpha1.NodeProfile) { p.Network.Gateway = "192.0.2.20" }, "gateway"},
		"no DNS":            {func(p *k4allv1alpha1.NodeProfile) { p.Network.DNS = nil }, "DNS server"},
		"a name as DNS":     {func(p *k4allv1alpha1.NodeProfile) { p.Network.DNS = []string{"one.one"} }, "DNS server"},
	} {
		p := testProfile()
		tc.change(p)
		if got := checkProfile(p); (tc.says == "") != (got == "") || !strings.Contains(got, tc.says) {
			t.Errorf("%s: %q, want %q in it", name, got, tc.says)
		}
		forAPerson(t, checkProfile(p))
	}
	if checkProfile(nil) == "" {
		t.Error("no profile is good")
	}
}

func (l *joinLab) profile(name string, change func(*k4allv1alpha1.NodeProfile)) *k4allv1alpha1.NodeJoinRequest {
	l.t.Helper()
	p := testProfile()
	if change != nil {
		change(p)
	}
	l.create(&k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: k4allv1alpha1.NodeJoinRequestSpec{Role: "worker", Form: k4allv1alpha1.NodeJoinProfile, Profile: p}})
	return l.reconcile(name)
}

func (l *joinLab) node(name, release string) {
	l.t.Helper()
	l.create(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name,
		Annotations: map[string]string{k4allv1alpha1.NodeReleaseAnnotation: release}}})
}

func (l *joinLab) release(name, release string) {
	l.t.Helper()
	node := &corev1.Node{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: name}, node); err != nil {
		l.t.Fatal(err)
	}
	node.Annotations[k4allv1alpha1.NodeReleaseAnnotation] = release
	if err := l.c.Update(context.Background(), node); err != nil {
		l.t.Fatal(err)
	}
}

func (l *joinLab) ready(name string, ready corev1.ConditionStatus) {
	l.t.Helper()
	node := &corev1.Node{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: name}, node); err != nil {
		l.t.Fatal(err)
	}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}
	if err := l.c.Status().Update(context.Background(), node); err != nil {
		l.t.Fatal(err)
	}
}

func TestNodeJoin_Volume(t *testing.T) {
	lab := newJoinLab(t)
	lab.node("volume-node-1", "v2.8.6")
	lab.node("volume-node-2", "v2.8.6")
	join := lab.profile("volume", nil)
	command := lab.command(join) // it is Ready, and the code is there too
	secret := lab.secrets(joinNamespace)[0]
	file := secret.Data[k4allv1alpha1.NodeJoinVolumeFileKey]
	if !bytes.Equal(readJoinVolume(t, secret.Data[k4allv1alpha1.NodeJoinVolumeKey]), file) {
		t.Error("the image has another file than node.json")
	}
	volume := joinVolume{}
	if err := json.Unmarshal(file, &volume); err != nil {
		t.Fatal(err)
	}
	if volume.Release != "v2.8.6" || volume.Disk != testProfile().Disk || volume.Join.Endpoint != "192.0.2.10:6443" ||
		len(volume.Join.CACertHashes) != 1 || volume.Join.CACertHashes[0] != lab.caHash ||
		!strings.Contains(command, volume.Join.Token) || volume.Join.ExpiresAt != join.Status.ExpiresAt.UTC().Format(time.RFC3339) {
		t.Errorf("node.json does not fit the join")
	}
	for _, says := range []string{"ISO of k4all v2.8.6", "k4allnode.iso", testProfile().Disk + " is erased"} {
		if !strings.Contains(join.Status.Message, says) {
			t.Errorf("message %q has no %q", join.Status.Message, says)
		}
	}
	if again := lab.reconcile("volume"); again.Status.Message != join.Status.Message {
		t.Errorf("a minute later the message is %q", again.Status.Message)
	}
	if strings.Contains(join.Status.Message, volume.Join.Token) {
		t.Error("the token is in the message")
	}
	lab.issue(lab.asks(join, "volume-node-1"))
	lab.skew = nodeJoinRegister + time.Minute // a Node that was there before
	lab.gone(lab.reconcile("volume"), k4allv1alpha1.NodeJoinJoined)
}

func TestNodeJoin_VolumeNotNow(t *testing.T) {
	lab := newJoinLab(t)
	join := lab.profile("no-release", nil)
	lab.gone(join, k4allv1alpha1.NodeJoinFailed)
	if !strings.Contains(join.Status.Message, "No node says which release") {
		t.Error(join.Status.Message)
	}
	lab.node("mixed-1", "v2.8.6")
	join = lab.profile("bad-network", func(p *k4allv1alpha1.NodeProfile) { p.Network.Gateway = "198.51.100.1" })
	lab.gone(join, k4allv1alpha1.NodeJoinFailed)
	if !strings.Contains(join.Status.Message, "gateway") {
		t.Error(join.Status.Message)
	}

	// In the middle of an upgrade: it waits, and then it opens.
	lab.node("mixed-2", "v2.8.7")
	join = lab.profile("mixed", nil)
	if join.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(join.Status.Message, "v2.8.6 (mixed-1), v2.8.7 (mixed-2)") {
		t.Errorf("%s: %s", join.Status.Phase, join.Status.Message)
	}
	if n := len(lab.secrets(kubeSystemNamespace)); n != 0 {
		t.Errorf("%d tokens while it waits", n)
	}
	lab.release("mixed-1", "v2.8.7")
	if join = lab.reconcile("mixed"); join.Status.Phase != k4allv1alpha1.NodeJoinReady {
		t.Errorf("%s: %s", join.Status.Phase, join.Status.Message)
	}
}

// An installer that does not know the volume erases another disk than the
// one of the profile.
func TestNodeJoin_VolumeNeedsAnInstallerThatKnowsIt(t *testing.T) {
	lab := newJoinLab(t)
	lab.node("old", "v2.8.5")
	join := lab.profile("too-old", nil)
	lab.gone(join, k4allv1alpha1.NodeJoinFailed)
	if !strings.Contains(join.Status.Message, "k4all v2.8.5, and its installer does not know the join volume") {
		t.Error(join.Status.Message)
	}
	lab.release("old", "v2.8.6-rc.1")
	if join = lab.profile("candidate", nil); join.Status.Phase != k4allv1alpha1.NodeJoinReady {
		t.Errorf("%s: %s", join.Status.Phase, join.Status.Message)
	}
}

// kubeadm refuses the name of a Ready node when the disk is erased already.
// The name of a node that is not Ready is that of a machine made anew.
func TestNodeJoin_VolumeForANameThatIsTaken(t *testing.T) {
	lab := newJoinLab(t)
	name := testProfile().Name
	lab.node(name, "v2.8.6")
	lab.ready(name, corev1.ConditionTrue)
	join := lab.profile("taken", nil)
	lab.gone(join, k4allv1alpha1.NodeJoinFailed)
	if !strings.Contains(join.Status.Message, "has a node "+name+" already, and it is Ready") {
		t.Error(join.Status.Message)
	}
	lab.ready(name, corev1.ConditionUnknown)
	if join = lab.profile("made-anew", nil); join.Status.Phase != k4allv1alpha1.NodeJoinReady {
		t.Errorf("%s: %s", join.Status.Phase, join.Status.Message)
	}
}

// A node that is gone for good on an older release does not stop the machine
// that takes its place, but it counts while an upgrade is under way.
func TestNodeJoin_VolumeBesideADeadNode(t *testing.T) {
	lab := newJoinLab(t)
	lab.node("alive", "v2.8.6")
	lab.ready("alive", corev1.ConditionTrue)
	lab.node("dead", "v2.8.5")
	lab.ready("dead", corev1.ConditionUnknown)
	// An external node has the oldest release of the others, and says nothing.
	lab.create(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other-linux", Annotations: map[string]string{
		k4allv1alpha1.NodeExternalAnnotation: "true", k4allv1alpha1.NodeReleaseAnnotation: "v2.8.5"}}})
	lab.ready("other-linux", corev1.ConditionTrue)
	ctx := context.Background()
	upgrade := &k4allv1alpha1.ClusterUpgrade{ObjectMeta: metav1.ObjectMeta{Name: k4allv1alpha1.ClusterUpgradeName},
		Spec: k4allv1alpha1.ClusterUpgradeSpec{TargetRelease: "v2.8.6"}}
	lab.create(upgrade)
	upgrade.Status.Phase = k4allv1alpha1.ClusterUpgradeProgressing
	if err := lab.c.Status().Update(ctx, upgrade); err != nil {
		t.Fatal(err)
	}
	join := lab.profile("place", nil)
	if join.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(join.Status.Message, "v2.8.5 (dead), v2.8.6 (alive)") {
		t.Errorf("in an upgrade: %s: %s", join.Status.Phase, join.Status.Message)
	}
	upgrade.Status.Phase = k4allv1alpha1.ClusterUpgradeFailed
	if err := lab.c.Status().Update(ctx, upgrade); err != nil {
		t.Fatal(err)
	}
	if join = lab.reconcile("place"); join.Status.Phase != k4allv1alpha1.NodeJoinReady || !strings.Contains(join.Status.Message, "ISO of k4all v2.8.6") {
		t.Errorf("no upgrade: %s: %s", join.Status.Phase, join.Status.Message)
	}
}
