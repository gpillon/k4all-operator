package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/egress/proxytest"
)

const testRelease = "v2.8.6"

// machineLab is a cluster with Cloister's kinds, a machine that waits in it,
// and the releases of k4all on a server of its own. The test plays Cloister.
type machineLab struct {
	*joinLab
	files map[string]string // what the releases have, by RELEASE/FILE
	fuse  int               // the write that fails, counted from 1; 0: none
	burnt bool              // that write came
	read  map[string]bool   // the namespaces whose Secrets were touched
}

func newMachineLab(t *testing.T, withoutCRDs ...string) *machineLab {
	t.Helper()
	for file, crd := range map[string]string{"cloister.magesgate.com_hosts.yaml": "hosts.cloister.magesgate.com",
		"k4all.cloister.magesgate.com_nodeapprovals.yaml": "nodeapprovals.k4all.cloister.magesgate.com"} {
		if !strings.Contains(strings.Join(withoutCRDs, " "), crd) {
			withTestCRD(t, filepath.Join("..", "..", "..", "testdata", "cloister", file), crd)
		}
	}
	l := &machineLab{joinLab: newJoinLab(t), files: map[string]string{}, read: map[string]bool{}}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cloisterNamespace}}
	if err := l.c.Create(context.Background(), ns); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = l.c.DeleteAllOf(context.Background(), &corev1.Secret{}, client.InNamespace(cloisterNamespace))
	})
	l.files[testRelease+"/installer-files.json"] = testInstallerList(testRelease, "x86_64")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch text, ok := l.files[strings.TrimPrefix(r.URL.Path, "/")]; {
		case !ok:
			http.NotFound(w, r)
		case text == "":
			w.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = w.Write([]byte(text))
		}
	}))
	t.Cleanup(server.Close)
	l.r.Installers = &InstallerLists{Client: server.Client(), Base: server.URL + "/"}
	l.create(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "first", Annotations: map[string]string{k4allv1alpha1.NodeReleaseAnnotation: testRelease}}})
	l.restart()
	return l
}

func testInstallerList(release string, architectures ...string) string {
	files := make([]string, 0, len(architectures)*len(installerFiles))
	for _, a := range architectures {
		for _, f := range installerFiles {
			files = append(files, fmt.Sprintf(`{"name": "x", "architecture": %q, "path": %q, "size": 1, "sha256": %q}`, a, f, strings.Repeat("e", 64)))
		}
	}
	image, digest, _ := strings.Cut(testImage, "@")
	return fmt.Sprintf(`{"schema": 1, "release": %q, "image": %q, "indexDigest": %q, "files": [%s]}`, release, image, digest, strings.Join(files, ","))
}

// restart is a new process of the operator: it knows nothing but the cluster.
// Its client notes whose Secrets it touches, and has the fuse.
func (l *machineLab) restart() {
	l.t.Helper()
	inner, err := client.NewWithWatch(envtestConfig(l.t), client.Options{Scheme: gateScheme(l.t)})
	if err != nil {
		l.t.Fatal(err)
	}
	secret := func(obj runtime.Object, namespace string) {
		switch obj.(type) {
		case *corev1.Secret, *corev1.SecretList:
			l.read[namespace] = true
		}
	}
	write := func() error {
		if l.fuse > 0 {
			if l.fuse--; l.fuse == 0 {
				l.burnt = true
				return errors.New("the operator stopped here")
			}
		}
		return nil
	}
	c := interceptor.NewClient(inner, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			secret(obj, key.Namespace)
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			o := client.ListOptions{}
			o.ApplyOptions(opts)
			secret(list, o.Namespace)
			return c.List(ctx, list, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			secret(obj, obj.GetNamespace())
			if err := write(); err != nil {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			secret(obj, obj.GetNamespace())
			if err := write(); err != nil {
				return err
			}
			return c.Delete(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := write(); err != nil {
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := write(); err != nil {
				return err
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	runner := *l.r.Runner
	runner.Client = c
	l.r = &NodeJoinReconciler{Client: c, APIReader: c, Recorder: l.events, Now: l.r.Now, Runner: &runner, Installers: l.r.Installers}
}

// host makes a machine that waits in Cloister, as testMachine describes it.
func (l *machineLab) host(change ...func(spec, status map[string]any)) {
	l.t.Helper()
	spec := map[string]any{}
	status := map[string]any{"start": testMachine().Start, "startedFrom": "Media", "inventory": map[string]any{"architecture": "amd64", "firmware": "UEFI",
		"manufacturer": "Example Corp.", "product": "Server 7", "serialNumber": "SN-7",
		"disks": []any{
			map[string]any{"name": "sda", "byID": "/dev/disk/by-id/wwn-0x1", "serial": "OTHER", "size": "500107862016"},
			map[string]any{"name": "sdb", "byID": "/dev/disk/by-id/wwn-0x2", "aliases": []any{testDiskPath}, "serial": "EXAMPLE 1234", "size": "500107862016"},
		},
		"nics": []any{map[string]any{"name": "eno1", "mac": "52:54:00:00:00:01"}, map[string]any{"name": "eno2", "mac": "52:54:00:00:00:02", "uplink": true}}}}
	for _, c := range change {
		c(spec, status)
	}
	u := l.cloisterHost(testMachine().Host)
	u.Object["spec"] = spec
	l.create(u)
	u.Object["status"] = status
	l.statusOf(u)
}

func (l *machineLab) cloisterHost(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(cloisterHostKind)
	u.SetNamespace(cloisterNamespace)
	u.SetName(name)
	return u
}

func (l *machineLab) statusOf(u *unstructured.Unstructured) {
	l.t.Helper()
	if err := l.c.Status().Update(context.Background(), u); err != nil {
		l.t.Fatal(err)
	}
}

func machineRequest(name string) *k4allv1alpha1.NodeJoinRequest {
	return &k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: k4allv1alpha1.NodeJoinRequestSpec{
		Role: "worker", TTL: "2h", Form: k4allv1alpha1.NodeJoinMachine, Machine: testMachine()}}
}

// ask makes a request for the machine, and reconciles it once.
func (l *machineLab) ask(name string, change ...func(*k4allv1alpha1.NodeJoinRequest)) *k4allv1alpha1.NodeJoinRequest {
	l.t.Helper()
	join := machineRequest(name)
	for _, c := range change {
		c(join)
	}
	l.create(join)
	return l.reconcile(name)
}

func (l *machineLab) approvals() []unstructured.Unstructured {
	l.t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(nodeApprovalKind)
	if err := l.c.List(context.Background(), list, client.InNamespace(cloisterNamespace)); err != nil {
		l.t.Fatal(err)
	}
	return list.Items
}

// says plays Cloister, which writes the status of the one approval.
func (l *machineLab) says(phase, message string, progress int64, fetched bool) {
	l.t.Helper()
	list := l.approvals()
	if len(list) != 1 {
		l.t.Fatalf("%d approvals", len(list))
	}
	status := map[string]any{"phase": phase, "message": message, "progress": progress}
	if fetched {
		status["fetchedAt"] = time.Now().UTC().Format(time.RFC3339)
	}
	list[0].Object["status"] = status
	l.statusOf(&list[0])
}

// kickstart is the one Secret in Cloister's namespace.
func (l *machineLab) kickstart() string {
	l.t.Helper()
	list := l.secrets(cloisterNamespace)
	if len(list) != 1 {
		l.t.Fatalf("%d Secrets with a kickstart", len(list))
	}
	return string(list[0].Data["kickstart"])
}

// closed: nothing is open any more, and the approvals that are left are those
// that say what became of a machine.
func (l *machineLab) closed(join *k4allv1alpha1.NodeJoinRequest, phase, says string, approvals int) {
	l.t.Helper()
	l.gone(join, phase)
	if n := len(l.secrets(cloisterNamespace)); n != 0 {
		l.t.Errorf("%s: %d kickstarts are left", phase, n)
	}
	if n := len(l.approvals()); n != approvals {
		l.t.Errorf("%s: %d approvals, want %d", phase, n, approvals)
	}
	if !strings.Contains(join.Status.Message, says) {
		l.t.Errorf("%s: %q, want %q", phase, join.Status.Message, says)
	}
	forAPerson(l.t, join.Status.Message)
}

// forAPerson: the message names nothing that only the API has. It is read on
// a page, beside a form with words.
func forAPerson(t *testing.T, message string) {
	t.Helper()
	if field := regexp.MustCompile(`\b(spec|status|features)\.\w+|\b[a-z]+[A-Z]\w*`).FindString(message); field != "" {
		t.Errorf("%q names the field %q", message, field)
	}
}

func (l *machineLab) token(join *k4allv1alpha1.NodeJoinRequest) string {
	l.t.Helper()
	list := l.secrets(kubeSystemNamespace)
	if len(list) != 1 || string(list[0].Data["token-id"]) != join.Status.TokenID {
		l.t.Fatalf("%d tokens, the request has %q", len(list), join.Status.TokenID)
	}
	return join.Status.TokenID + "." + string(list[0].Data["token-secret"])
}

func TestNodeJoinRequest_MachineSpec(t *testing.T) {
	l := newJoinLab(t)
	for name, tc := range map[string]struct {
		change func(*k4allv1alpha1.NodeJoinRequestSpec)
		wrong  string
	}{
		"good":                {func(*k4allv1alpha1.NodeJoinRequestSpec) {}, ""},
		"no serial":           {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Machine.Disk.Serial = "" }, ""},
		"no machine":          {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Machine = nil }, "with the form machine"},
		"another form":        {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Form = "command" }, "with the form machine"},
		"a control plane":     {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Role = k4allv1alpha1.NodeJoinControl }, ""},
		"one for 3h":          {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Role, s.TTL = k4allv1alpha1.NodeJoinControl, "3h" }, "at most 2h"},
		"one for 1h":          {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Role, s.TTL = k4allv1alpha1.NodeJoinControl, "1h" }, "at least 2h"},
		"too short":           {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.TTL = "119m" }, "at least 2h"},
		"the default time":    {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.TTL = "" }, "at least 2h"},
		"sda":                 {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Machine.Disk.Path = "/dev/sda" }, "path"},
		"no start":            {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Machine.Start = "" }, "start"},
		"a name of two lines": {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Machine.Name = "a\nb" }, "name"},
		"a key of two lines":  {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Machine.User.SSHKeys[0] += "\nreboot" }, "sshKeys"},
		"no login":            {func(s *k4allv1alpha1.NodeJoinRequestSpec) { s.Machine.User.SSHKeys = nil }, "nobody can log in"},
	} {
		join := machineRequest("spec")
		tc.change(&join.Spec)
		err := l.c.Create(context.Background(), join)
		if (tc.wrong == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.wrong)) {
			t.Errorf("%s: %v, want %q", name, err, tc.wrong)
		}
		if err == nil {
			join.Spec.Machine.Disk.Path += "-2"
			if err := l.c.Update(context.Background(), join); err == nil || !strings.Contains(err.Error(), "cannot change") {
				t.Errorf("%s: another disk: %v", name, err)
			}
			_ = l.c.Delete(context.Background(), join)
		}
	}
}

// The contract with Cloister, word by word.
func TestNodeJoinMachine_Approval(t *testing.T) {
	l := newMachineLab(t)
	l.host()
	join := l.ask("m", func(j *k4allv1alpha1.NodeJoinRequest) { j.Spec.Machine.Network = fixedNetwork() })
	if join.Status.Phase != k4allv1alpha1.NodeJoinReady || join.Status.SecretRef != nil || len(l.secrets(joinNamespace)) != 0 {
		t.Fatalf("opened: %+v", join.Status)
	}
	token := l.token(join)

	list := l.approvals()
	if len(list) != 1 {
		t.Fatalf("%d approvals", len(list))
	}
	begin := join.CreationTimestamp.Add(30 * time.Minute).UTC().Format(time.RFC3339)
	if b := join.Status.Machine.BeginBefore; b == nil || b.UTC().Format(time.RFC3339) != begin {
		t.Errorf("the machine may begin until %v, want %s", b, begin)
	}
	spec, _ := json.Marshal(list[0].Object["spec"])
	want, _ := json.Marshal(map[string]any{"hostName": "machine-1", "start": testMachine().Start,
		"disk": map[string]any{"path": testDiskPath, "serial": "EXAMPLE 1234", "bytes": 500107862016},
		"installer": map[string]any{"release": testRelease, "listURL": l.r.Installers.Base + testRelease + "/installer-files.json",
			"listSHA256": hashHex([]byte(l.files[testRelease+"/installer-files.json"]), 64)},
		"kernelArguments":     []string{"ip=192.0.2.20::192.0.2.1:255.255.255.0::eno2:none", "nameserver=192.0.2.1", "nameserver=192.0.2.2"},
		"kickstartSecretName": list[0].GetName(), "expiresAt": begin})
	if string(spec) != string(want) {
		t.Errorf("the approval:\n%s\nwant\n%s", spec, want)
	}
	if o := list[0].GetOwnerReferences(); len(o) != 1 || o[0].UID != join.UID {
		t.Errorf("the approval belongs to %v", o)
	}
	secret := l.secrets(cloisterNamespace)[0]
	if o := secret.OwnerReferences; len(o) != 1 || o[0].UID != list[0].GetUID() || o[0].Kind != "NodeApproval" || secret.Name != list[0].GetName() {
		t.Errorf("the Secret %s belongs to %v", secret.Name, o)
	}
	ks := l.kickstart()
	for _, line := range []string{"ignoredisk --only-use=" + testDiskPath + "\n", "--url=" + testImage + " ", `"token": "` + token + `"`, l.caHash,
		"--device=52:54:00:00:00:02 --ip=192.0.2.20 ", "--hostname=worker-7\n", `"expiresAt": "` + join.Status.ExpiresAt.UTC().Format(time.RFC3339) + `"`} {
		if !strings.Contains(ks, line) {
			t.Errorf("the kickstart has no %q", line)
		}
	}
}

func TestNodeJoinMachine_FollowsCloister(t *testing.T) {
	l := newMachineLab(t)
	l.host()
	join := l.ask("m")
	token := l.token(join)
	begin := join.CreationTimestamp.Add(30 * time.Minute).UTC().Format(time.RFC3339)

	// Cloister does not answer, refuses for now, accepts.
	if join = l.reconcile("m"); !strings.Contains(join.Status.Message, "Waits for Cloister") {
		t.Errorf("no answer yet: %q", join.Status.Message)
	}
	l.skew = 3 * time.Minute
	if join = l.reconcile("m"); !strings.Contains(join.Status.Message, "Cloister does not answer") {
		t.Errorf("no answer: %q", join.Status.Message)
	}
	l.says("Refused", "the machine is in maintenance", 0, false)
	if join = l.reconcile("m"); join.Status.Phase != k4allv1alpha1.NodeJoinReady || !strings.Contains(join.Status.Message, "in maintenance. It looks again until "+begin) {
		t.Errorf("refused: %+v", join.Status)
	}
	l.says("Accepted", "The machine is kept for this node.", 0, false)
	if join = l.reconcile("m"); join.Status.Message != "The machine is kept for this node." || len(l.secrets(cloisterNamespace)) != 1 {
		t.Errorf("accepted: %q", join.Status.Message)
	}

	// The machine has its data: the kickstart goes, the token stays.
	l.says("Installing", "The system is written to the disk: 4096 MiB.", 50, true)
	join = l.reconcile("m")
	if m := join.Status.Machine; m.Phase != "Installing" || m.Progress != 50 || m.FetchedAt == nil || m.InstalledAt != nil ||
		m.Message != "The system is written to the disk: 4096 MiB." || m.Release != testRelease || !strings.Contains(join.Status.Message, "being installed (50 %)") {
		t.Errorf("installing: %q %+v", join.Status.Message, m)
	}
	if n := len(l.secrets(cloisterNamespace)); n != 0 || l.token(join) != token {
		t.Errorf("%d kickstarts are left", n)
	}
	// Past the time to begin: that counts for a machine without data only.
	l.skew = 61 * time.Minute
	l.says("Installed", "", 100, true)
	if join = l.reconcile("m"); join.Status.Phase != k4allv1alpha1.NodeJoinReady || !strings.Contains(join.Status.Message, "Waits for the node") {
		t.Errorf("installed: %+v", join.Status)
	}
	l.skew += 11 * time.Minute
	if join = l.reconcile("m"); !strings.Contains(join.Status.Message, "no node has asked to join") || !strings.Contains(join.Status.Message, "k4all-join") {
		t.Errorf("no node: %q", join.Status.Message)
	}
}

func TestNodeJoinMachine_Node(t *testing.T) {
	l := newMachineLab(t)
	l.host()
	join := l.ask("m")
	token := l.token(join)
	l.says("Installed", "", 100, true)

	// Another node is not this one; the one with the token is.
	l.create(labNode("stranger", false))
	setNodeReady(t, l.c, "stranger", true, time.Now())
	if join = l.reconcile("m"); join.Status.Phase != k4allv1alpha1.NodeJoinReady {
		t.Fatalf("a node without the token: %+v", join.Status)
	}
	l.issue(l.asks(join, "worker-7"))
	l.create(labNode("worker-7", false))
	join = l.reconcile("m")
	l.closed(join, k4allv1alpha1.NodeJoinJoined, "worker-7 joined", 1)
	if _, told, _ := unstructured.NestedSlice(l.approvals()[0].Object, "status", "conditions"); told {
		t.Error("Cloister was told of a node that is not Ready")
	}
	setNodeReady(t, l.c, "worker-7", true, time.Now())
	join = l.reconcile("m")
	status := l.approvals()[0].Object["status"].(map[string]any)
	conditions, _ := status["conditions"].([]any)
	if !join.Status.NodeReady || len(conditions) != 1 || status["phase"] != "Installed" {
		t.Fatalf("Ready: %+v, Cloister was told %v", join.Status, status)
	}
	if c := conditions[0].(map[string]any); c["type"] != "NodeReady" || c["status"] != "True" || c["message"] != "worker-7" {
		t.Errorf("Cloister was told %v", c)
	}

	// Nothing secret but in the two Secrets, and no other Secrets touched.
	said, _ := json.Marshal([]any{join, l.approvals()})
	close(l.events.Events)
	for e := range l.events.Events {
		said = append(said, e...)
	}
	_, half, _ := strings.Cut(token, ".")
	if strings.Contains(string(said), half) || strings.Contains(string(said), base64.StdEncoding.EncodeToString([]byte(half))) {
		t.Error("the token is in the request, the approval or an event")
	}
	for ns := range l.read {
		if ns != cloisterNamespace && ns != kubeSystemNamespace && ns != joinNamespace {
			t.Errorf("the operator looked at the Secrets of %q", ns)
		}
	}
}

// The request says which machine it was, also when Cloister does not have it
// any more.
func TestNodeJoinMachine_WhichMachine(t *testing.T) {
	l := newMachineLab(t)
	l.host()
	l.ask("m")
	l.says("Installed", "", 100, true)
	if err := l.c.Delete(context.Background(), l.cloisterHost("machine-1")); err != nil {
		t.Fatal(err)
	}
	if m := l.reconcile("m").Status.Machine; m.SerialNumber != "SN-7" || m.Manufacturer != "Example Corp." || m.Product != "Server 7" {
		t.Errorf("%+v", m)
	}
}

// Cloister hears that the node is Ready also when somebody deletes the request
// before. The request does not wait for ever.
func TestNodeJoinMachine_DeletedBeforeTheNodeIsReady(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Name: "m"}
	for name, tc := range map[string]struct {
		do   func(l *machineLab)
		told bool
	}{
		"Ready": {func(l *machineLab) { setNodeReady(l.t, l.c, "worker-7", true, time.Now()) }, true},
		"never": {func(l *machineLab) { l.skew = nodeJoinSlow }, false},
		"node-gone": {func(l *machineLab) {
			_ = l.c.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-7"}})
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newMachineLab(t)
			l.host()
			join := l.ask("m")
			l.says("Installed", "", 100, true)
			l.issue(l.asks(join, "worker-7"))
			l.create(labNode("worker-7", false))
			l.closed(l.reconcile("m"), k4allv1alpha1.NodeJoinJoined, "worker-7 joined", 1)
			l.reconcile("m")
			if err := l.c.Delete(ctx, join); err != nil {
				t.Fatal(err)
			}
			if join = l.reconcile("m"); join.UID == "" || !strings.Contains(join.Status.Message, "This request goes when Cloister knows") {
				t.Fatalf("deleted: %+v", join.Status)
			}
			tc.do(l)
			result, err := l.r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			if err != nil {
				t.Fatal(err)
			}
			if tc.told && result.RequeueAfter != time.Second {
				t.Errorf("the request goes after %s", result.RequeueAfter)
			}
			if name == "node-gone" {
				// No event of the Node comes any more: it looks by itself.
				if result.RequeueAfter <= 0 || result.RequeueAfter > nodeJoinSlow+time.Second {
					t.Errorf("looks again after %s", result.RequeueAfter)
				}
				l.skew = nodeJoinSlow
			}
			if join = l.reconcile("m"); join.UID != "" {
				t.Errorf("the request is still there: %v %+v", join.Finalizers, join.Status)
			}
			if _, told, _ := unstructured.NestedSlice(l.approvals()[0].Object, "status", "conditions"); told != tc.told {
				t.Errorf("Cloister was told: %v", told)
			}
		})
	}
}

func TestNodeJoinMachine_Refusals(t *testing.T) {
	l := newMachineLab(t)
	setNodeReady(t, l.c, "first", true, time.Now())
	nested := func(m map[string]any, value any, path ...string) {
		if err := unstructured.SetNestedField(m, value, path...); err != nil {
			t.Fatal(err)
		}
	}
	noHost := func(_, status map[string]any) { delete(status, "start") }
	for name, tc := range map[string]struct {
		host    func(spec, status map[string]any)
		request func(*k4allv1alpha1.NodeJoinRequest)
		files   map[string]string
		says    string
		pending bool
	}{
		"no such machine": {request: func(j *k4allv1alpha1.NodeJoinRequest) { j.Spec.Machine.Host = "other" }, says: "has no machine other"},
		"no start":        {host: noHost, says: "before Cloister was updated"},
		"started again":   {host: func(_, s map[string]any) { s["start"] = "ffff" }, says: "started again"},
		"a hosted cluster has it": {host: func(_, s map[string]any) {
			s["claimedBy"] = map[string]any{"cluster": "demo", "namespace": "n", "pool": "p", "machine": "m"}
		}, says: "belongs to the hosted cluster demo"},
		"approved for hosted clusters": {host: func(s, _ map[string]any) { s["approved"] = true }, says: "approved for hosted clusters"},
		"it is a node already": {host: func(_, s map[string]any) {
			s["k4all"] = map[string]any{"approval": "old", "approvalUID": "u", "release": testRelease, "step": "Joined", "since": "2030-01-31T12:00:00Z"}
		}, says: "taken already"},
		"no inventory": {host: func(_, s map[string]any) { delete(s, "inventory") }, says: "has not told Cloister its hardware"},
		"no such disk": {request: func(j *k4allv1alpha1.NodeJoinRequest) { j.Spec.Machine.Disk.Path += "5" }, says: "has no disk " + testDiskPath + "5"},
		"another serial": {request: func(j *k4allv1alpha1.NodeJoinRequest) { j.Spec.Machine.Disk.Serial = "X" },
			says: `has the serial number "EXAMPLE 1234" and not "X"`},
		"a serial that the request has not": {request: func(j *k4allv1alpha1.NodeJoinRequest) { j.Spec.Machine.Disk.Serial = "" }, says: "serial number"},
		"another disk has the same name": {host: func(_, s map[string]any) {
			disks := s["inventory"].(map[string]any)["disks"].([]any)
			disks[0].(map[string]any)["serial"] = "EXAMPLE 1234"
			disks[1].(map[string]any)["aliases"] = []any{testDiskPath, "/dev/disk/by-path/pci-0000:00:1f.2-ata-2"}
		}, says: "For this one it is /dev/disk/by-path/pci-0000:00:1f.2-ata-2."},
		"over the network":            {host: func(_, s map[string]any) { s["startedFrom"] = "Network" }, says: "allow a start from the network"},
		"by its baseboard controller": {host: func(_, s map[string]any) { s["startedFrom"] = "Baseboard" }, says: "started through its baseboard controller"},
		"nobody says how it started":  {host: func(_, s map[string]any) { delete(s, "startedFrom") }, says: "does not say how the machine machine-1 started"},
		"another size": {request: func(j *k4allv1alpha1.NodeJoinRequest) { j.Spec.Machine.Disk.Size = resource.MustParse("500107862017") },
			says: "has the size"},
		"a wrong gateway": {request: func(j *k4allv1alpha1.NodeJoinRequest) {
			j.Spec.Machine.Network = fixedNetwork()
			j.Spec.Machine.Network.Gateway = "203.0.113.1"
		}, says: "The gateway is no other address in the network"},
		"the name of a Ready node": {request: func(j *k4allv1alpha1.NodeJoinRequest) { j.Spec.Machine.Name = "first" }, says: "a node first already"},
		"no such card": {request: func(j *k4allv1alpha1.NodeJoinRequest) {
			j.Spec.Machine.Network = &k4allv1alpha1.NodeProfileNetwork{Interface: "eno9"}
		}, says: "no network card eno9. It has: eno1 (52:54:00:00:00:01), eno2"},
		"no card for the address": {host: func(_, s map[string]any) { delete(s["inventory"].(map[string]any), "nics") }, request: func(j *k4allv1alpha1.NodeJoinRequest) {
			j.Spec.Machine.Network = fixedNetwork()
		}, says: "choose the card that gets the address"},
		"an old release":       {files: map[string]string{}, says: "k4all v2.8.6 has not published the files of its installer"},
		"no list for the kind": {host: func(_, s map[string]any) { nested(s, "arm64", "inventory", "architecture") }, says: `architecture of the machine ("arm64")`},
		"a list of another release": {files: map[string]string{testRelease + "/installer-files.json": testInstallerList("v2.8.5", "x86_64")},
			says: "is not the list of v2.8.6"},
		"a list that has another format": {files: map[string]string{testRelease + "/installer-files.json": `{"schema": 2}`}, says: "update the operator"},
		"no way to GitHub":               {files: map[string]string{testRelease + "/installer-files.json": ""}, says: "502 Bad Gateway. Its proxy is that of the ClusterConfig", pending: true},
	} {
		t.Run(strings.ReplaceAll(name, " ", "-"), func(t *testing.T) {
			outer := l.t
			l.t = t
			defer func() { l.t = outer }()
			files := l.files
			if tc.files != nil {
				l.files = tc.files
			}
			defer func() { l.files = files }()
			if tc.host != nil {
				l.host(tc.host)
			} else {
				l.host()
			}
			var change []func(*k4allv1alpha1.NodeJoinRequest)
			if tc.request != nil {
				change = append(change, tc.request)
			}
			join := l.ask("refused", change...)
			if !tc.pending {
				l.closed(join, k4allv1alpha1.NodeJoinFailed, tc.says, 0)
			} else if join.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(join.Status.Message, tc.says) ||
				len(l.secrets(kubeSystemNamespace)) != 0 || len(l.approvals()) != 0 {
				t.Errorf("%+v", join.Status)
			}
			if !strings.Contains(join.Status.Message, "Nothing was erased.") {
				t.Errorf("%q does not say that nothing was erased", join.Status.Message)
			}
			_ = l.c.Delete(context.Background(), join)
			l.reconcile("refused")
		})
	}

	// It waits for GitHub no longer than the machine may begin.
	l.host()
	l.files = map[string]string{testRelease + "/installer-files.json": ""}
	l.ask("late")
	l.skew = 61 * time.Minute
	l.closed(l.reconcile("late"), k4allv1alpha1.NodeJoinExpired, "could not begin", 0)
}

func TestNodeJoinMachine_WithoutCloister(t *testing.T) {
	const hosts, approvals = "hosts.cloister.magesgate.com", "nodeapprovals.k4all.cloister.magesgate.com"
	t.Run("absent", func(t *testing.T) {
		l := newMachineLab(t, hosts, approvals)
		join := l.ask("m")
		l.gone(join, k4allv1alpha1.NodeJoinFailed)
		if !strings.Contains(join.Status.Message, "has no Cloister") {
			t.Errorf("%q", join.Status.Message)
		}
		forAPerson(t, join.Status.Message)
	})
	t.Run("too-old", func(t *testing.T) {
		l := newMachineLab(t, approvals)
		l.host()
		join := l.ask("m")
		l.gone(join, k4allv1alpha1.NodeJoinFailed)
		if !strings.Contains(join.Status.Message, "update Cloister") {
			t.Errorf("%q", join.Status.Message)
		}
	})
}

// The release of a node goes into an address: a node cannot name another
// repository with it. A cluster patch has the installer of its image release.
func TestInstallerLists(t *testing.T) {
	l := newMachineLab(t)
	l.host()
	node := &corev1.Node{}
	set := func(release string) {
		t.Helper()
		if err := l.c.Get(context.Background(), types.NamespacedName{Name: "first"}, node); err != nil {
			t.Fatal(err)
		}
		node.Annotations[k4allv1alpha1.NodeReleaseAnnotation] = release
		if err := l.c.Update(context.Background(), node); err != nil {
			t.Fatal(err)
		}
	}
	l.files["evil/installer-files.json"] = testInstallerList("evil", "x86_64")
	for _, release := range []string{"evil", "v2.8.6/../evil", "v2.8.6?x"} {
		set(release)
		l.closed(l.ask("evil"), k4allv1alpha1.NodeJoinFailed, "do not name a release", 0)
		_ = l.c.Delete(context.Background(), machineRequest("evil"))
		l.reconcile("evil")
	}
	set("v2.8.7")
	l.files["v2.8.7/upgrade-graph.json"] = `{"schema": 1, "releases": [{"version": "v2.8.6", "kind": "patch", "minFrom": "v2.8.0",
		"kubernetes": "1.36.8", "crio": "1.36.1", "fedora": 45}],
		"clusterPatches": [{"version": "v2.8.7", "imageRelease": "v2.8.6", "manifest": "https://example.org/m.yaml", "manifestSha256": "` + strings.Repeat("a", 64) + `"}]}`
	join := l.ask("patch")
	if join.Status.Phase != k4allv1alpha1.NodeJoinReady || join.Status.Machine.Release != testRelease || !strings.Contains(l.kickstart(), testImage) {
		t.Errorf("a cluster patch: %+v", join.Status)
	}
}

// The list comes through the proxy of the ClusterConfig, as the operator's other
// downloads.
func TestInstallerLists_ThroughTheProxyOfTheCluster(t *testing.T) {
	l := newMachineLab(t)
	l.host()
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		t.Setenv(name, "")
	}
	place := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text, ok := l.files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = w.Write([]byte(text))
	}))
	t.Cleanup(place.Close)
	proxy := proxytest.New(t, map[string]string{"releases.example:80": strings.TrimPrefix(place.URL, "http://")})
	login := proxy.WantLogin("operator", "pa55word")
	l.create(&k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"}, Spec: k4allv1alpha1.ClusterConfigSpec{
		Proxy: proxyOf(login), Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: calicoCNI}}}})

	// As cmd/main.go makes the reconciler. This proxy does not let it to GitHub.
	releases := l.r.Installers
	l.r.Installers = nil
	join := l.ask("m")
	proxy.WantAsked(t, "the releases of k4all", "CONNECT github.com:443")
	if m := join.Status.Message; join.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(m, "through the proxy "+proxy.Host()+" of the ClusterConfig") ||
		strings.Contains(m, "pa55word") {
		t.Errorf("no way to GitHub: %s %q", join.Status.Phase, m)
	}

	lists := &InstallerLists{Egress: hooks.DownloadSource(l.c), Base: "http://releases.example/"}
	if list, err := lists.get(context.Background(), testRelease); err != nil || list.image != testImage {
		t.Errorf("the list: %+v, %v", list, err)
	}
	proxy.WantAsked(t, "the list", "GET http://releases.example/"+testRelease+"/installer-files.json")

	// The machine itself gets no proxy.
	l.r.Installers = releases
	if join = l.reconcile("m"); join.Status.Phase != k4allv1alpha1.NodeJoinReady {
		t.Fatalf("with the list: %+v", join.Status)
	}
	if ks := l.kickstart(); strings.Contains(ks, proxy.Host()) || !strings.Contains(ks, "\nregistry='ghcr.io'\n") {
		t.Error("the kickstart has the proxy, or not the registry")
	}
}

func TestNodeJoinMachine_OneRequestForAMachine(t *testing.T) {
	l := newMachineLab(t)
	l.host()
	first := l.ask("first")
	second := l.ask("second")
	if second.Status.Phase != k4allv1alpha1.NodeJoinFailed || !strings.Contains(second.Status.Message, "taken already, by the NodeApproval "+first.Status.Machine.Approval) {
		t.Errorf("the second: %+v", second.Status)
	}
	if first = l.reconcile("first"); first.Status.Phase != k4allv1alpha1.NodeJoinReady || len(l.approvals()) != 1 || len(l.secrets(kubeSystemNamespace)) != 1 {
		t.Errorf("the first: %+v", first.Status)
	}
	// The first one ended: the machine is free again.
	_ = l.c.Delete(context.Background(), first)
	l.reconcile("first")
	if len(l.approvals())+len(l.secrets(kubeSystemNamespace))+len(l.secrets(cloisterNamespace)) != 0 {
		t.Error("a deleted request leaves something")
	}
	// Two that nobody has opened yet: the first one counts.
	l.create(machineRequest("b"))
	l.create(machineRequest("a"))
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	l.create(machineRequest("0"))
	if late := l.reconcile("0"); late.Status.Phase != k4allv1alpha1.NodeJoinFailed || !strings.Contains(late.Status.Message, "was there first") {
		t.Errorf("the late one: %+v", late.Status)
	}
	open := 0
	for _, name := range []string{"b", "a"} {
		if l.reconcile(name).Status.Phase == k4allv1alpha1.NodeJoinReady {
			open++
		}
	}
	if open != 1 {
		t.Errorf("%d requests have the machine", open)
	}
}

// The node is gone and so is the Host, and the request that made it is still
// in the list with its approval: the machine waits again, and is free.
func TestNodeJoinMachine_AgainAfterItsNode(t *testing.T) {
	l := newMachineLab(t)
	l.host()
	old := l.ask("old")
	l.says("Installed", "", 100, true)
	l.issue(l.asks(old, "worker-7"))
	node := labNode("worker-7", false)
	l.create(node)
	setNodeReady(t, l.c, "worker-7", true, time.Now())
	l.closed(l.reconcile("old"), k4allv1alpha1.NodeJoinJoined, "worker-7 joined", 1)
	for _, gone := range []client.Object{node, l.cloisterHost(testMachine().Host)} {
		if err := l.c.Delete(context.Background(), gone); err != nil {
			t.Fatal(err)
		}
	}

	l.host(func(_, status map[string]any) { status["start"] = "0123456789abcdef" })
	again := func(j *k4allv1alpha1.NodeJoinRequest) { j.Spec.Machine.Start = "0123456789abcdef" }
	join := l.ask("new", again)
	if join.Status.Phase != k4allv1alpha1.NodeJoinReady || len(l.approvals()) != 2 {
		t.Fatalf("%d approvals, and the new request: %+v", len(l.approvals()), join.Status)
	}
	// The new approval does keep the machine.
	if third := l.ask("third", again); third.Status.Phase != k4allv1alpha1.NodeJoinFailed ||
		!strings.Contains(third.Status.Message, "taken already, by the NodeApproval "+join.Status.Machine.Approval) {
		t.Errorf("the third: %+v", third.Status)
	}
	if old = l.reconcile("old"); old.Status.Phase != k4allv1alpha1.NodeJoinJoined {
		t.Errorf("the old request: %+v", old.Status)
	}
}

func TestNodeJoinMachine_Ends(t *testing.T) {
	for name, tc := range map[string]struct {
		do        func(l *machineLab, join *k4allv1alpha1.NodeJoinRequest)
		phase     string
		says      string
		approvals int
		erased    bool
	}{
		"failed after it had the data": {func(l *machineLab, _ *k4allv1alpha1.NodeJoinRequest) {
			l.says("Failed", "The installer stopped talking within 5 minutes", 30, true)
		}, "Failed", "stopped talking within 5 minutes. The join data are not valid", 1, true},
		"refused for good": {func(l *machineLab, _ *k4allv1alpha1.NodeJoinRequest) {
			l.says("Refused", "the machine started again", 0, false)
			u := l.cloisterHost("machine-1")
			if err := l.c.Get(context.Background(), client.ObjectKeyFromObject(u), u); err != nil {
				l.t.Fatal(err)
			}
			_ = unstructured.SetNestedField(u.Object, "ffff", "status", "start")
			l.statusOf(u)
		}, "Failed", "started again since", 0, false},
		"not begun in time": {func(l *machineLab, _ *k4allv1alpha1.NodeJoinRequest) { l.skew = time.Hour }, "Expired", "did not begin", 0, false},
		"Cloister ended it": {func(l *machineLab, _ *k4allv1alpha1.NodeJoinRequest) {
			l.says("Failed", "ended", 0, false)
			l.skew = time.Hour
		}, "Expired", "did not begin", 1, false},
		"no node in time": {func(l *machineLab, _ *k4allv1alpha1.NodeJoinRequest) {
			l.says("Installed", "", 100, true)
			l.skew = 2 * time.Hour
		}, "Expired", "no node joined in time", 1, true},
		"over while it writes": {func(l *machineLab, _ *k4allv1alpha1.NodeJoinRequest) {
			l.says("Installing", "", 10, true)
			l.skew = 2 * time.Hour
		}, "Expired", "no node joined in time", 1, true},
		"the approval is away": {func(l *machineLab, _ *k4allv1alpha1.NodeJoinRequest) {
			u := l.approvals()[0]
			_ = l.c.Delete(context.Background(), &u)
		}, "Failed", "was deleted", 0, false},
		"the token is away": {func(l *machineLab, _ *k4allv1alpha1.NodeJoinRequest) {
			_ = l.c.DeleteAllOf(context.Background(), &corev1.Secret{}, client.InNamespace(kubeSystemNamespace))
		}, "Failed", "token of this join was deleted", 0, false},
		"a stranger's name": {func(l *machineLab, join *k4allv1alpha1.NodeJoinRequest) {
			l.says("Installed", "", 100, true)
			l.issue(l.asks(join, "stranger"))
			l.create(labNode("stranger", false))
			setNodeReady(l.t, l.c, "stranger", true, time.Now())
		}, "Failed", "somebody else had them", 1, true},
		"a node before the machine had the data": {func(l *machineLab, join *k4allv1alpha1.NodeJoinRequest) {
			l.says("Accepted", "", 0, false)
			l.issue(l.asks(join, "worker-7"))
			l.create(labNode("worker-7", false))
			setNodeReady(l.t, l.c, "worker-7", true, time.Now())
		}, "Failed", "did not have them yet", 0, true},
	} {
		t.Run(strings.ReplaceAll(name, " ", "-"), func(t *testing.T) {
			l := newMachineLab(t)
			l.host()
			join := l.ask("m")
			l.token(join)
			tc.do(l, join)
			// Twice: an end stays one.
			for range 2 {
				join = l.reconcile("m")
				l.closed(join, tc.phase, tc.says, tc.approvals)
			}
			if said := strings.Contains(join.Status.Message, "Nothing was erased."); said == tc.erased {
				t.Errorf("%q", join.Status.Message)
			}
			for _, a := range l.approvals() {
				if _, told, _ := unstructured.NestedSlice(a.Object, "status", "conditions"); told {
					t.Error("Cloister was told of a Ready node")
				}
			}
		})
	}
}

// The operator stops at each of its writes in turn, and a new one goes on:
// nothing is there twice, and nothing stays open.
func TestNodeJoinMachine_Restart(t *testing.T) {
	l := newMachineLab(t)
	l.host()
	ctx := context.Background()
	reconcile := func(n int) (stopped bool) {
		l.fuse, l.burnt = n, false
		_, _ = l.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "m"}})
		stopped, l.fuse = l.burnt, 0
		l.restart()
		return stopped
	}
	steps := map[string]int{}
	for n := 1; ; n++ {
		l.create(machineRequest("m"))
		stopped := reconcile(n)
		join := l.reconcile("m")
		if join.Status.Phase != k4allv1alpha1.NodeJoinReady || len(l.approvals()) != 1 || !strings.Contains(l.kickstart(), l.token(join)) {
			t.Fatalf("opening, stopped at write %d: %+v", n, join.Status)
		}
		if m := join.Status.Machine; m.SerialNumber != "SN-7" || m.BeginBefore == nil {
			t.Errorf("opening, stopped at write %d: the machine is %+v", n, m)
		}
		// The end, stopped at the same write.
		for _, end := range []string{"deleted", "expired"} {
			if end == "deleted" && n%2 == 0 || end == "expired" && n%2 == 1 {
				continue
			}
			for k := 1; ; k++ {
				if end == "deleted" {
					_ = l.c.Delete(ctx, join)
				} else {
					l.skew = time.Hour
				}
				again := reconcile(k)
				l.reconcile("m")
				if left := len(l.approvals()) + len(l.secrets(kubeSystemNamespace)) + len(l.secrets(cloisterNamespace)); left != 0 {
					t.Errorf("%s, stopped at write %d: %d objects are left", end, k, left)
				}
				l.skew = 0
				_ = l.c.Delete(ctx, join)
				l.reconcile("m")
				if !again {
					steps[end] = k - 1
					break
				}
				l.create(machineRequest("m"))
				join = l.reconcile("m")
			}
		}
		if !stopped {
			steps["open"] = n - 1
			break
		}
	}
	// The finalizer, the token, the approval, the kickstart, the status; and
	// the approval, the kickstart, the token, then the finalizer or the status.
	if steps["open"] != 5 || steps["deleted"] != 4 || steps["expired"] != 4 {
		t.Errorf("writes: %v", steps)
	}
}

// What the person says about the start goes into the approval, and nothing
// else changes. A disk with a twin is taken by its place.
func TestNodeJoinMachine_WantedAllTheSame(t *testing.T) {
	const place = "/dev/disk/by-path/pci-0000:00:1f.2-ata-2"
	for _, wanted := range []bool{false, true} {
		t.Run(fmt.Sprintf("wanted-%v", wanted), func(t *testing.T) {
			l := newMachineLab(t)
			l.host(func(_, s map[string]any) {
				disks := s["inventory"].(map[string]any)["disks"].([]any)
				disks[0].(map[string]any)["serial"] = "EXAMPLE 1234"
				disks[1].(map[string]any)["aliases"] = []any{testDiskPath, place}
				if wanted {
					s["startedFrom"] = "Network"
				}
			})
			join := l.ask("m", func(j *k4allv1alpha1.NodeJoinRequest) {
				j.Spec.Machine.Disk.Path, j.Spec.Machine.AllowNetworkStart = place, wanted
			})
			if join.Status.Phase != k4allv1alpha1.NodeJoinReady {
				t.Fatalf("wanted %v: %+v", wanted, join.Status)
			}
			spec := l.approvals()[0].Object["spec"].(map[string]any)
			if said, _ := spec["allowNetworkStart"].(bool); said != wanted || spec["disk"].(map[string]any)["path"] != place {
				t.Errorf("wanted %v: the approval %v", wanted, spec)
			}
			// Looked at again, it is the same approval.
			if again := l.reconcile("m"); again.Status.Phase != k4allv1alpha1.NodeJoinReady || len(l.approvals()) != 1 {
				t.Errorf("wanted %v: %+v", wanted, again.Status)
			}
			_ = l.c.Delete(context.Background(), join)
			l.reconcile("m")
		})
	}
}

// The token lives longer than all that Cloister waits for (contract with
// Cloister: 10 minutes to the first word, 20 of silence).
func TestNodeJoinMachine_TokenOutlivesTheInstallation(t *testing.T) {
	const firstWord, installation, silence = 10 * time.Minute, 30 * time.Minute, 20 * time.Minute
	if spare := nodeJoinInstall - firstWord - installation - silence - nodeJoinFirstBoot; spare < 0 {
		t.Errorf("the token ends %s too early", -spare)
	}
}

// The Host of a machine goes when its Node is gone for good, and only then.
func TestNodeJoinMachine_HostOfANodeThatIsGone(t *testing.T) {
	l := newMachineLab(t)
	ctx := context.Background()
	taken := func(name, step, node string, since time.Time) {
		u := l.cloisterHost(name)
		l.create(u)
		k := map[string]any{"approval": "a-" + name, "approvalUID": "u", "release": testRelease, "step": step, "since": since.UTC().Format(time.RFC3339)}
		if node != "" {
			k["nodeName"] = node
		}
		u.Object["status"] = map[string]any{"k4all": k}
		l.statusOf(u)
	}
	start := time.Now()
	taken("stays", "Joined", "first", start)
	taken("replaced", "Joined", "first", start.Add(-24*time.Hour))
	taken("gone", "Joined", "worker-8", start)
	taken("comes-back", "Joined", "worker-9", start)
	taken("waits", "Installed", "", start)
	taken("nameless", "Joined", "", start)
	l.create(l.cloisterHost("free"))
	left := func() string {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(cloisterHostKind)
		if err := l.c.List(ctx, list, client.InNamespace(cloisterNamespace)); err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(list.Items))
		for i := range list.Items {
			names = append(names, list.Items[i].GetName())
		}
		return strings.Join(names, " ")
	}
	const all = "comes-back free gone nameless replaced stays waits"
	gone := map[types.UID]time.Time{}
	at := func(after time.Duration, want string) {
		t.Helper()
		l.skew = after
		if err := l.r.releaseHosts(ctx, gone); err != nil {
			t.Fatal(err)
		}
		if got := left(); got != want {
			t.Errorf("after %s: %s, want %s", after, got, want)
		}
	}
	at(0, all)
	at(59*time.Minute, all)
	back := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-9"}}
	l.create(back)
	at(61*time.Minute, "comes-back free nameless stays waits")
	// Away once more: the time begins again.
	if err := l.c.Delete(ctx, back); err != nil {
		t.Fatal(err)
	}
	at(62*time.Minute, "comes-back free nameless stays waits")
	at(121*time.Minute, "comes-back free nameless stays waits")
	at(123*time.Minute, "free nameless stays waits")
}
