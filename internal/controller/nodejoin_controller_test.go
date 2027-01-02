package controller

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// joinLab is a cluster that nodes join: the envtest API server. The test
// plays the kubelet of the new node, the controller manager that issues its
// certificate, and kubeadm.
type joinLab struct {
	t      *testing.T
	c      client.Client
	r      *NodeJoinReconciler
	events *events.FakeRecorder
	skew   time.Duration // of the operator's clock
	log    string        // of the upload's pod
	caHash string
}

const joinNamespace = "default"

func newJoinLab(t *testing.T) *joinLab {
	t.Helper()
	lab := &joinLab{t: t, c: envtestClient(t), events: events.NewFakeRecorder(50)}
	lab.r = &NodeJoinReconciler{Client: lab.c, APIReader: lab.c, Recorder: lab.events,
		Now: func() time.Time { return time.Now().Add(lab.skew) },
		Runner: &NodeRunner{Client: lab.c, Namespace: joinNamespace,
			Logs: func(context.Context, string, string) (string, error) { return lab.log, nil }}}

	caPEM, ca := selfSigned(t, "kubernetes")
	sum := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
	lab.caHash = "sha256:" + hex.EncodeToString(sum[:])
	lab.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-public", Name: "cluster-info"},
		Data: map[string]string{"kubeconfig": fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: ""
  cluster: {server: "https://192.0.2.10:6443", certificate-authority-data: %s}
`, base64.StdEncoding.EncodeToString(caPEM))}})
	t.Cleanup(func() {
		ctx := context.Background()
		joins := &k4allv1alpha1.NodeJoinRequestList{}
		_ = lab.c.List(ctx, joins)
		for i := range joins.Items {
			joins.Items[i].Finalizers = nil
			_ = lab.c.Update(ctx, &joins.Items[i])
			_ = lab.c.Delete(ctx, &joins.Items[i])
		}
		for _, ns := range []string{joinNamespace, kubeSystemNamespace} {
			_ = lab.c.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(ns))
		}
		_ = lab.c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(joinNamespace), client.GracePeriodSeconds(0))
		_ = lab.c.DeleteAllOf(ctx, &certificatesv1.CertificateSigningRequest{})
	})
	return lab
}

// selfSigned is a certificate, as PEM and parsed.
func selfSigned(t *testing.T, name string) ([]byte, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), parsed
}

// create makes an object, gone at the end of the test.
func (l *joinLab) create(obj client.Object) {
	l.t.Helper()
	if err := l.c.Create(context.Background(), obj); err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { _ = l.c.Delete(context.Background(), obj) })
}

func (l *joinLab) request(name, role string) *k4allv1alpha1.NodeJoinRequest {
	l.t.Helper()
	l.create(&k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: k4allv1alpha1.NodeJoinRequestSpec{Role: role}})
	return l.reconcile(name)
}

// reconcile runs one step, and shows the request after it.
func (l *joinLab) reconcile(name string) *k4allv1alpha1.NodeJoinRequest {
	l.t.Helper()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}
	if _, err := l.r.Reconcile(context.Background(), req); err != nil {
		l.t.Fatalf("Reconcile %s: %v", name, err)
	}
	join := &k4allv1alpha1.NodeJoinRequest{}
	if err := l.c.Get(context.Background(), req.NamespacedName, join); client.IgnoreNotFound(err) != nil {
		l.t.Fatal(err)
	}
	return join
}

func (l *joinLab) secrets(namespace string) []corev1.Secret {
	l.t.Helper()
	list := &corev1.SecretList{}
	if err := l.c.List(context.Background(), list, client.InNamespace(namespace)); err != nil {
		l.t.Fatal(err)
	}
	return list.Items
}

// command is what the code of an open join says.
func (l *joinLab) command(join *k4allv1alpha1.NodeJoinRequest) string {
	l.t.Helper()
	if join.Status.Phase != k4allv1alpha1.NodeJoinReady || join.Status.SecretRef == nil {
		l.t.Fatalf("not open: %+v", join.Status)
	}
	secret := &corev1.Secret{}
	ref := types.NamespacedName{Namespace: join.Status.SecretRef.Namespace, Name: join.Status.SecretRef.Name}
	if err := l.c.Get(context.Background(), ref, secret); err != nil {
		l.t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(string(secret.Data[k4allv1alpha1.NodeJoinCodeKey]))
	if err != nil {
		l.t.Fatal(err)
	}
	return string(raw)
}

// asks plays a kubelet with the token: it asks for the certificate of node.
func (l *joinLab) asks(join *k4allv1alpha1.NodeJoinRequest, node string) *certificatesv1.CertificateSigningRequest {
	l.t.Helper()
	config := rest.CopyConfig(envtestConfig(l.t))
	config.Impersonate = rest.ImpersonationConfig{UserName: "system:bootstrap:" + join.Status.TokenID,
		Groups: []string{"system:masters"}}
	kubelet, err := client.New(config, client.Options{Scheme: gateScheme(l.t)})
	if err != nil {
		l.t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		l.t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "system:node:" + node, Organization: []string{"system:nodes"}}}, key)
	if err != nil {
		l.t.Fatal(err)
	}
	csr := &certificatesv1.CertificateSigningRequest{ObjectMeta: metav1.ObjectMeta{GenerateName: "node-csr-"},
		Spec: certificatesv1.CertificateSigningRequestSpec{SignerName: certificatesv1.KubeAPIServerClientKubeletSignerName,
			Request: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
			Usages:  []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth}}}
	if err := kubelet.Create(context.Background(), csr); err != nil {
		l.t.Fatal(err)
	}
	return csr
}

// issue plays the controller manager: it approves and signs.
func (l *joinLab) issue(csr *certificatesv1.CertificateSigningRequest) {
	l.t.Helper()
	ctx := context.Background()
	csr.Status.Conditions = []certificatesv1.CertificateSigningRequestCondition{{Type: certificatesv1.CertificateApproved,
		Status: corev1.ConditionTrue, Reason: "AutoApproved", LastUpdateTime: metav1.Now()}}
	if err := l.c.SubResource("approval").Update(ctx, csr); err != nil {
		l.t.Fatal(err)
	}
	csr.Status.Certificate, _ = selfSigned(l.t, "node")
	if err := l.c.Status().Update(ctx, csr); err != nil {
		l.t.Fatal(err)
	}
}

// gone tells that nothing a join could be opened with is left.
func (l *joinLab) gone(join *k4allv1alpha1.NodeJoinRequest, phase string) {
	l.t.Helper()
	if join.Status.Phase != phase {
		l.t.Fatalf("phase %q, want %q: %s", join.Status.Phase, phase, join.Status.Message)
	}
	if s := append(l.secrets(kubeSystemNamespace), l.secrets(joinNamespace)...); len(s) != 0 {
		l.t.Errorf("%s: %d Secrets are left, the first is %s", phase, len(s), s[0].Name)
	}
	if phase != "" && (join.Status.SecretRef != nil || join.Status.CompletionTime == nil) {
		l.t.Errorf("%s: status %+v", phase, join.Status)
	}
}

func TestNodeJoinRequest_Spec(t *testing.T) {
	l := newJoinLab(t)
	ctx := context.Background()
	for _, tc := range []struct{ role, ttl, wrong string }{
		{"worker", "", ""}, {"worker", "5m", ""}, {"worker", "24h", ""}, {"control", "2h", ""}, {"control", "1h30m", ""},
		{"worker", "4m", "at least 5m"}, {"worker", "24h1m", "at most 24h"}, {"control", "2h1m", "at most 2h"},
		{"worker", "300s", "ttl"}, {"worker", "abc", "ttl"}, {"bootstrap", "", "role"}, {"", "", "role"},
	} {
		join := &k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: "spec"},
			Spec: k4allv1alpha1.NodeJoinRequestSpec{Role: tc.role, TTL: tc.ttl}}
		err := l.c.Create(ctx, join)
		if tc.wrong == "" {
			if err != nil {
				t.Errorf("%s %q: %v", tc.role, tc.ttl, err)
				continue
			}
			if tc.ttl == "" && (join.Spec.TTL != "30m" || join.Spec.Form != "command") {
				t.Errorf("the defaults: %+v", join.Spec)
			}
			join.Spec.TTL = "10m"
			if err := l.c.Update(ctx, join); err == nil || !strings.Contains(err.Error(), "cannot change") {
				t.Errorf("a changed spec: %v", err)
			}
			_ = l.c.Delete(ctx, join)
		} else if err == nil || !strings.Contains(err.Error(), tc.wrong) {
			t.Errorf("%s %q: %v, want an error with %q", tc.role, tc.ttl, err, tc.wrong)
		}
	}
}

func TestNodeJoin_Worker(t *testing.T) {
	l := newJoinLab(t)
	ctx := context.Background()
	join := l.request("w", "worker")

	tokens := l.secrets(kubeSystemNamespace)
	if len(tokens) != 1 || join.Status.TokenID == "" || tokens[0].Name != "bootstrap-token-"+join.Status.TokenID {
		t.Fatalf("token %q, %d Secrets", join.Status.TokenID, len(tokens))
	}
	// What kubeadm token create writes.
	token := tokens[0]
	if token.Type != "bootstrap.kubernetes.io/token" {
		t.Errorf("type %s", token.Type)
	}
	for key, want := range map[string]string{"token-id": join.Status.TokenID, "usage-bootstrap-authentication": "true",
		"usage-bootstrap-signing": "true", "auth-extra-groups": "system:bootstrappers:kubeadm:default-node-token",
		"expiration": join.Status.ExpiresAt.UTC().Format(time.RFC3339)} {
		if got := string(token.Data[key]); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if left := time.Until(join.Status.ExpiresAt.Time); left < 29*time.Minute || left > 30*time.Minute {
		t.Errorf("open for %s", left)
	}
	secret := string(token.Data["token-secret"])
	if !regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}$`).MatchString(join.Status.TokenID + "." + secret) {
		t.Error("not the form of a bootstrap token")
	}
	want := "kubeadm join 192.0.2.10:6443 --token " + join.Status.TokenID + "." + secret + " --discovery-token-ca-cert-hash " + l.caHash + "\n"
	if got := l.command(join); got != want {
		t.Error("the code is not what kubeadm prints")
	}

	// Asked, issued, registered: only then the token goes.
	csr := l.asks(join, "kube-worker-1")
	if join = l.reconcile("w"); join.Status.Phase != k4allv1alpha1.NodeJoinReady || !strings.Contains(join.Status.Message, "kube-worker-1 asked") {
		t.Fatalf("asked: %+v", join.Status)
	}
	l.issue(csr)
	if join = l.reconcile("w"); join.Status.Phase != k4allv1alpha1.NodeJoinReady || len(l.secrets(kubeSystemNamespace)) != 1 {
		t.Fatalf("the kubelet still reads its certificate with the token: %+v", join.Status)
	}
	l.create(labNode("kube-worker-1", false))
	join = l.reconcile("w")
	l.gone(join, k4allv1alpha1.NodeJoinJoined)
	if join.Status.NodeName != "kube-worker-1" || join.Status.NodeReady || !strings.Contains(join.Status.Message, "not Ready yet") {
		t.Errorf("joined: %+v", join.Status)
	}
	node := &corev1.Node{}
	if err := l.c.Get(ctx, types.NamespacedName{Name: "kube-worker-1"}, node); err != nil {
		t.Fatal(err)
	}
	if _, ok := node.Labels["node-role.kubernetes.io/worker"]; !ok {
		t.Error("the role label is missing")
	}

	// A Node that never gets Ready is said, and one that does too.
	l.skew = 16 * time.Minute
	if join = l.reconcile("w"); !strings.Contains(join.Status.Message, "still not Ready") || len(join.Finalizers) != 0 {
		t.Errorf("a slow node: %v %+v", join.Finalizers, join.Status)
	}
	setNodeReady(t, l.c, "kube-worker-1", true, time.Now())
	if join = l.reconcile("w"); !join.Status.NodeReady || join.Status.Message != "kube-worker-1 joined. It is Ready." {
		t.Errorf("a Ready node: %+v", join.Status)
	}

	// No secret half in the request or in an event.
	raw, _ := json.Marshal(join)
	close(l.events.Events)
	said := string(raw)
	for e := range l.events.Events {
		said += e
	}
	if strings.Contains(said, secret) || !strings.Contains(said, "NodeJoinJoined") {
		t.Error("the request or its events: the token is in them, or the event is missing")
	}
}

func TestNodeJoin_Ends(t *testing.T) {
	l := newJoinLab(t)
	ctx := context.Background()

	// The time is over.
	l.request("late", "worker")
	l.skew = 29 * time.Minute
	if join := l.reconcile("late"); join.Status.Phase != k4allv1alpha1.NodeJoinReady {
		t.Fatalf("before its time: %+v", join.Status)
	}
	l.skew = 30 * time.Minute
	late := l.reconcile("late")
	l.gone(late, k4allv1alpha1.NodeJoinExpired)
	l.skew = 0
	// A node was in time, and seen after the end.
	l.issue(l.asks(late, "last-second"))
	l.create(labNode("last-second", false))
	if join := l.reconcile("late"); join.Status.Phase != k4allv1alpha1.NodeJoinJoined || join.Status.NodeName != "last-second" {
		t.Errorf("in the last second: %+v", join.Status)
	}

	// The token was deleted by somebody else.
	l.request("cut", "worker")
	for _, s := range l.secrets(kubeSystemNamespace) {
		_ = l.c.Delete(ctx, &s)
	}
	l.gone(l.reconcile("cut"), k4allv1alpha1.NodeJoinExpired)

	// The request is deleted.
	join := l.request("deleted", "worker")
	if err := l.c.Delete(ctx, join); err != nil {
		t.Fatal(err)
	}
	if join = l.reconcile("deleted"); join.Name != "" {
		t.Errorf("still there: %v", join.Finalizers)
	}
	l.gone(join, "")
}

// The operator stops between the token and the status: one token stays, the
// one of the code.
func TestNodeJoin_Restart(t *testing.T) {
	l := newJoinLab(t)
	join := l.request("r", "worker")
	first := join.Status.TokenID
	join.Status = k4allv1alpha1.NodeJoinRequestStatus{}
	if err := l.c.Status().Update(context.Background(), join); err != nil {
		t.Fatal(err)
	}
	join = l.reconcile("r")
	tokens := l.secrets(kubeSystemNamespace)
	if len(tokens) != 1 || join.Status.TokenID == first || tokens[0].Name != "bootstrap-token-"+join.Status.TokenID {
		t.Fatalf("%d tokens, status %+v", len(tokens), join.Status)
	}
	if !strings.Contains(l.command(join), " --token "+join.Status.TokenID+".") {
		t.Error("the code has another token")
	}
	// It stops between the end of the join and the status.
	l.issue(l.asks(join, "kw"))
	l.create(labNode("kw", false))
	if _, err := l.r.clean(context.Background(), join); err != nil {
		t.Fatal(err)
	}
	if join = l.reconcile("r"); join.Status.Phase != k4allv1alpha1.NodeJoinJoined || join.Status.NodeName != "kw" {
		t.Errorf("after the restart: %+v", join.Status)
	}
}

func TestNodeJoin_TwoMachines(t *testing.T) {
	l := newJoinLab(t)
	join := l.request("two", "worker")
	l.issue(l.asks(join, "kw-a"))
	// The same machine asked twice: one node.
	l.issue(l.asks(join, "kw-a"))
	if join = l.reconcile("two"); join.Status.Phase != k4allv1alpha1.NodeJoinReady {
		t.Fatalf("one node: %+v", join.Status)
	}
	// Creation times are whole seconds, and the first machine is the older one.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	l.issue(l.asks(join, "kw-b"))
	join = l.reconcile("two")
	l.gone(join, k4allv1alpha1.NodeJoinFailed)
	// The API server counts in seconds: which one was the first is not known here.
	names := append([]string{join.Status.NodeName}, join.Status.OtherNodeNames...)
	listed := strings.Join(names, ", ")
	slices.Sort(names)
	if !slices.Equal(names, []string{"kw-a", "kw-b"}) || !strings.Contains(join.Status.Message, listed) {
		t.Errorf("two nodes: %+v", join.Status)
	}

	// The second one is seen after the join was closed.
	join = l.request("after", "worker")
	l.issue(l.asks(join, "kw-c"))
	l.create(labNode("kw-c", false))
	join = l.reconcile("after")
	l.gone(join, k4allv1alpha1.NodeJoinJoined)
	l.issue(l.asks(join, "kw-d"))
	if join = l.reconcile("after"); join.Status.Phase != k4allv1alpha1.NodeJoinFailed || strings.Join(join.Status.OtherNodeNames, " ") != "kw-d" {
		t.Errorf("a second node after the join: %+v", join.Status)
	}
}

func TestNodeJoin_NameAndNoNode(t *testing.T) {
	l := newJoinLab(t)
	// A Node of that name was there before: that it exists says nothing.
	l.create(labNode("old", false))
	time.Sleep(1100 * time.Millisecond) // the API server's times have seconds
	join := l.request("again", "worker")
	l.issue(l.asks(join, "old"))
	if join = l.reconcile("again"); join.Status.Phase != k4allv1alpha1.NodeJoinReady || len(l.secrets(kubeSystemNamespace)) != 1 {
		t.Fatalf("closed before the kubelet had its certificate: %+v", join.Status)
	}
	l.skew = nodeJoinRegister + time.Second
	join = l.reconcile("again")
	l.gone(join, k4allv1alpha1.NodeJoinJoined)
	if !strings.Contains(join.Status.Message, "there before. It is not Ready yet") {
		t.Errorf("an old name: %s", join.Status.Message)
	}

	// A certificate, and no Node: closed all the same.
	l.skew = 0
	join = l.request("none", "worker")
	l.issue(l.asks(join, "ghost"))
	l.skew = nodeJoinRegister + time.Second
	join = l.reconcile("none")
	l.gone(join, k4allv1alpha1.NodeJoinFailed)
	if join.Status.NodeName != "ghost" || !strings.Contains(join.Status.Message, "no such Node") {
		t.Errorf("no Node: %+v", join.Status)
	}
	l.create(labNode("ghost", false))
	if join = l.reconcile("none"); join.Status.Phase != k4allv1alpha1.NodeJoinJoined {
		t.Errorf("its Node came late: %+v", join.Status)
	}
}

// An operator whose clock is behind makes no token that is over.
func TestNodeJoin_Clock(t *testing.T) {
	l := newJoinLab(t)
	l.skew = -2 * time.Hour
	join := l.request("clock", "worker")
	if left := time.Until(join.Status.ExpiresAt.Time); left < 29*time.Minute {
		t.Errorf("the token is valid for %s", left)
	}
}

// One whose clock is ahead would keep the cluster open for longer.
func TestNodeJoin_ClockAhead(t *testing.T) {
	l := newJoinLab(t)
	l.skew = 24 * time.Hour
	join := l.request("clock-ahead", "worker")
	l.gone(join, k4allv1alpha1.NodeJoinFailed)
	if !strings.Contains(join.Status.Message, "ahead of the API server's") {
		t.Error(join.Status.Message)
	}
}

// Velero restores a request without its status, so a closed one looks new.
func TestNodeJoin_ARequestFromABackupOpensNothing(t *testing.T) {
	l := newJoinLab(t)
	l.create(&k4allv1alpha1.NodeJoinRequest{Spec: k4allv1alpha1.NodeJoinRequestSpec{Role: "worker"},
		ObjectMeta: metav1.ObjectMeta{Name: "restored", Labels: map[string]string{
			"velero.io/backup-name": "daily-1", "velero.io/restore-name": "daily-1-restore"}}})
	join := l.reconcile("restored")
	l.gone(join, k4allv1alpha1.NodeJoinFailed)
	if !strings.Contains(join.Status.Message, "from a backup (Velero's restore daily-1-restore)") {
		t.Error(join.Status.Message)
	}
}

func TestNodeJoin_NoClusterInfo(t *testing.T) {
	l := newJoinLab(t)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-public", Name: "cluster-info"}}
	if err := l.c.Delete(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
	join := l.request("lost", "worker")
	l.gone(join, k4allv1alpha1.NodeJoinFailed)
	if !strings.Contains(join.Status.Message, "cluster-info is missing") {
		t.Error(join.Status.Message)
	}
}

func TestNodeJoin_ControlRefused(t *testing.T) {
	l := newJoinLab(t)
	l.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: "kubeadm-config"},
		Data: map[string]string{"ClusterConfiguration": "kind: ClusterConfiguration\n"}})
	join := l.request("c", "control")
	l.gone(join, k4allv1alpha1.NodeJoinFailed)
	if join.Status.TokenID != "" || !strings.Contains(join.Status.Message, "cannot take another control plane") {
		t.Errorf("refused: %+v", join.Status)
	}
}

// shares gives the cluster an API address of its own and a control plane.
func (l *joinLab) shares() {
	l.t.Helper()
	l.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: "kubeadm-config"},
		Data: map[string]string{"ClusterConfiguration": "controlPlaneEndpoint: 192.0.2.10:6443\n"}})
	for _, n := range []string{"cp-a", "cp-b", "cp-c"} {
		l.create(labNode(n, true))
		setNodeReady(l.t, l.c, n, n != "cp-a", time.Now())
	}
}

// uploads plays kubeadm: the certificates, encrypted with key, and the
// token that is their end.
func (l *joinLab) uploads(key string) {
	l.t.Helper()
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 32 {
		l.t.Fatalf("not a key of kubeadm: %d bytes, %v", len(raw), err)
	}
	block, _ := aes.NewCipher(raw)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	proxy := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: "bootstrap-token-proxy1"}}
	if err := l.c.Create(context.Background(), proxy); err != nil {
		l.t.Fatal(err)
	}
	if err := l.c.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: "kubeadm-certs",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Secret", Name: proxy.Name, UID: proxy.UID}}},
		Data: map[string][]byte{"ca.crt": gcm.Seal(nonce, nonce, []byte("the CA"), nil)}}); err != nil {
		l.t.Fatal(err)
	}
}

func (l *joinLab) pod() *corev1.Pod {
	l.t.Helper()
	pods := &corev1.PodList{}
	if err := l.c.List(context.Background(), pods, client.InNamespace(joinNamespace), client.HasLabels{nodeJoinLabel}); err != nil {
		l.t.Fatal(err)
	}
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp.IsZero() {
			return &pods.Items[i]
		}
	}
	return nil
}

func (l *joinLab) podEnds(log string) {
	l.t.Helper()
	pod := l.pod()
	pod.Status.Phase, l.log = corev1.PodSucceeded, log
	if err := l.c.Status().Update(context.Background(), pod); err != nil {
		l.t.Fatal(err)
	}
}

func TestNodeJoin_Control(t *testing.T) {
	l := newJoinLab(t)
	l.shares()
	other := labNode("another-linux", true)
	other.Annotations = map[string]string{k4allv1alpha1.NodeExternalAnnotation: "true"}
	l.create(other)
	setNodeReady(t, l.c, other.Name, true, time.Now())
	join := l.request("c1", "control")
	codes := l.secrets(joinNamespace)
	if join.Status.Phase != k4allv1alpha1.NodeJoinPending || join.Status.SecretRef != nil || len(codes) != 1 || len(l.secrets(kubeSystemNamespace)) != 0 {
		t.Fatalf("before the upload: %d Secrets, %+v", len(codes), join.Status)
	}
	key := string(codes[0].Data["certificate-key"])
	pod := l.pod()
	if pod == nil || pod.Spec.NodeName != "cp-b" {
		t.Fatalf("the upload is not on the first Ready control plane of k4all: %+v", pod)
	}
	if raw, _ := json.Marshal(pod); strings.Contains(string(raw), key) {
		t.Error("the pod's spec has the key")
	}
	if c := pod.Spec.Containers[0].Command; !strings.HasSuffix(c[len(c)-1], " < /k4all-input/certificate-key") || pod.Spec.Volumes[0].Secret.Items[0].Key != "certificate-key" {
		t.Errorf("the key's way: %v", c)
	}

	// One at a time.
	if other := l.request("c2", "control"); other.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(other.Status.Message, "the request c1 to end") {
		t.Errorf("a second one: %+v", other.Status)
	}
	if worker := l.request("w", "worker"); worker.Status.Phase != k4allv1alpha1.NodeJoinReady {
		t.Errorf("a worker does not wait: %+v", worker.Status)
	} else if err := l.c.Delete(context.Background(), worker); err != nil {
		t.Fatal(err)
	}
	l.reconcile("w")

	l.uploads(key)
	l.podEnds(`K4ALL-RESULT {"exit":0}`)
	join = l.reconcile("c1")
	if got := l.command(join); !strings.HasSuffix(got, l.caHash+" --control-plane --certificate-key "+key+"\n") {
		t.Error("the code does not make a control plane")
	}
	if l.pod() != nil {
		t.Error("the pod is left")
	}
	if left := time.Until(join.Status.ExpiresAt.Time); left > 2*time.Hour {
		t.Errorf("open for %s", left)
	}

	l.issue(l.asks(join, "cp-d"))
	l.create(labNode("cp-d", false))
	setNodeReady(t, l.c, "cp-d", true, time.Now())
	join = l.reconcile("c1")
	l.gone(join, k4allv1alpha1.NodeJoinJoined)
	if join.Status.NodeReady || !strings.Contains(join.Status.Message, "no control plane yet") {
		t.Errorf("only its kubelet is there: %+v", join.Status)
	}
	node := &corev1.Node{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "cp-d"}, node); err != nil {
		t.Fatal(err)
	}
	l.skew = 16 * time.Minute
	if join = l.reconcile("c1"); !strings.Contains(join.Status.Message, "did not become a control plane") {
		t.Errorf("it stopped halfway: %+v", join.Status)
	}
	l.skew = 0
	node.Labels["node-role.kubernetes.io/control-plane"] = ""
	if err := l.c.Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	if join = l.reconcile("c1"); !join.Status.NodeReady {
		t.Errorf("a control plane: %+v", join.Status)
	}
	if _, ok := node.Labels["node-role.kubernetes.io/worker"]; ok {
		t.Error("a control plane with the label of a worker")
	}
	if other := l.reconcile("c2"); !strings.Contains(other.Status.Message, "uploads the certificates") {
		t.Errorf("the second one goes on: %+v", other.Status)
	}
}

// The pod that uploads the certificates runs on a control plane, told by its role
// label. Without a Ready one there is no pod.
func TestNodeJoin_TheUploadRunsOnAControlPlane(t *testing.T) {
	l := newJoinLab(t)
	l.shares()
	for i, nodeType := range []string{"control", "bootstrap"} {
		worker := labNode(fmt.Sprintf("a-worker-%d", i), false)
		worker.Labels["node-role.kubernetes.io/worker"] = ""
		worker.Annotations = map[string]string{k4allv1alpha1.NodeTypeAnnotation: nodeType}
		l.create(worker)
		setNodeReady(t, l.c, worker.Name, true, time.Now())
	}
	ready := func(is bool) {
		t.Helper()
		for _, n := range []string{"cp-b", "cp-c"} {
			setNodeReady(t, l.c, n, is, time.Now())
		}
	}
	waits := func(step string, join *k4allv1alpha1.NodeJoinRequest) {
		t.Helper()
		if pod := l.pod(); pod != nil {
			t.Fatalf("%s: the pod is on %s", step, pod.Spec.NodeName)
		}
		if join.Status.Phase != k4allv1alpha1.NodeJoinPending {
			t.Errorf("%s: %+v", step, join.Status)
		}
	}

	ready(false)
	join := l.request("c", "control")
	waits("no control plane is Ready", join)
	if codes := l.secrets(joinNamespace); len(codes) != 0 || !strings.Contains(join.Status.Message, "Waits for a control plane that is Ready") ||
		!strings.Contains(join.Status.Message, "node-role.kubernetes.io/control-plane") {
		t.Errorf("no control plane is Ready: %d Secrets, %q", len(codes), join.Status.Message)
	}
	forAPerson(t, join.Status.Message)

	ready(true)
	l.reconcile("c")
	pod := l.pod()
	if pod == nil || pod.Spec.NodeName != "cp-b" {
		t.Fatalf("the upload is not on the first Ready control plane: %+v", pod)
	}

	// The pod is gone, and the key is there still.
	ready(false)
	if err := l.c.Delete(context.Background(), pod, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	waits("no control plane is Ready any more", l.reconcile("c"))
	l.skew = nodeJoinUpload + time.Minute
	join = l.reconcile("c")
	l.gone(join, k4allv1alpha1.NodeJoinFailed)
	if !strings.Contains(join.Status.Message, "no control plane could do it") || l.pod() != nil {
		t.Errorf("too late: %+v", join.Status)
	}
}

func TestNodeJoin_ControlUploadFails(t *testing.T) {
	l := newJoinLab(t)
	l.shares()
	l.request("exit", "control")
	l.podEnds(`K4ALL-RESULT {"exit":3}`)
	join := l.reconcile("exit")
	l.gone(join, k4allv1alpha1.NodeJoinFailed)
	if !strings.Contains(join.Status.Message, "kubeadm on cp-b could not upload") || !strings.Contains(join.Status.Message, "exit status 3") {
		t.Error(join.Status.Message)
	}

	// Somebody else's certificates are not this request's: neither used nor
	// deleted.
	l.request("other", "control")
	key, _ := newCertificateKey()
	l.uploads(key)
	l.podEnds(`K4ALL-RESULT {"exit":0}`)
	if join = l.reconcile("other"); join.Status.Phase != k4allv1alpha1.NodeJoinFailed || join.Status.TokenID != "" || len(l.secrets(kubeSystemNamespace)) != 2 {
		t.Errorf("another upload: %d Secrets, %+v", len(l.secrets(kubeSystemNamespace)), join.Status)
	}
	if err := l.c.DeleteAllOf(context.Background(), &corev1.Secret{}, client.InNamespace(kubeSystemNamespace)); err != nil {
		t.Fatal(err)
	}

	// Deleted while the pod still runs: the certificates could come after.
	join = l.request("runs", "control")
	if err := l.c.Delete(context.Background(), join); err != nil {
		t.Fatal(err)
	}
	if join = l.reconcile("runs"); join.Name == "" {
		t.Error("the request is gone, and its pod may still upload")
	}
	key = string(l.secrets(joinNamespace)[0].Data["certificate-key"])
	l.uploads(key)
	if err := l.c.DeleteAllOf(context.Background(), &corev1.Pod{}, client.InNamespace(joinNamespace), client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	if join = l.reconcile("runs"); join.Name != "" {
		t.Error("the request is left")
	}
	l.gone(join, "")
}

// The script gives kubeadm the key in its configuration, and says nothing
// of what kubeadm prints.
func TestNodeJoin_UploadScript(t *testing.T) {
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	fake := "#!/bin/sh\n[ \"$1\" = version ] && { echo v1.37.0; exit 0; }\necho \"args: $*\" > " + seen + "\ncat /dev/stdin >> " + seen +
		"\necho \"Using certificate key: $(cat " + seen + ")\"\nexit $KUBEADM_EXIT\n"
	if err := os.WriteFile(filepath.Join(dir, "kubeadm"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	key, err := newCertificateKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"0", "3"} {
		cmd := exec.Command("/bin/sh", "-c", uploadCertificatesScript)
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "KUBEADM_EXIT=" + status}
		cmd.Stdin = strings.NewReader(key)
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != "K4ALL-RESULT {\"exit\":"+status+"}\n" {
			t.Errorf("exit %s: %v, %q", status, err, bytes.ReplaceAll(out, []byte(key), []byte("KEY")))
		}
	}
	raw, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	args, config, _ := strings.Cut(string(raw), "\n")
	if strings.Contains(args, key) || !strings.Contains(config, "kind: InitConfiguration\ncertificateKey: "+key+"\n") ||
		!strings.Contains(config, "kubernetesVersion: v1.37.0") {
		t.Error("the key is not in kubeadm's configuration, or it is in its arguments")
	}

	// etcd is asked first. What it says is that of etcd 3.5, the last member
	// never started.
	const cpA, cpB, noName = `{"ID":"443629905751424238","name":"cp-a","peerURLs":["https://10.0.0.1:2380"],"clientURLs":["https://10.0.0.1:2379"]}`,
		`{"ID":"443629905751424239","name":"cp-b","peerURLs":["https://10.0.0.2:2380"]}`, `{"ID":"16889441523264044971","peerURLs":["https://10.0.0.5:2380"],"isLearner":true}`
	manifests := t.TempDir()
	if err := os.WriteFile(filepath.Join(manifests, "etcd.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(uploadCertificatesScript, "/etc/kubernetes/manifests", manifests)
	for name, tc := range map[string]struct{ nodes, says, want string }{
		"all have a node":  {"cp-a cp-b", `{"members":[` + cpA + "," + cpB + `]}`, `{"exit":0}`},
		"one is left":      {"cp-a cp-bb", `{"members":[` + cpA + "," + cpB + `]}`, `{"exit":91,"left":[{"id":"443629905751424239","name":"cp-b","peer":"https://10.0.0.2:2380"}]}`},
		"one never began":  {"cp-a", `{"members":[` + cpA + "," + noName + `]}`, `{"exit":91,"left":[{"id":"16889441523264044971","name":"","peer":"https://10.0.0.5:2380"}]}`},
		"an error of etcd": {"cp-a", `{"error":"etcdserver: request timed out","code":14}`, `{"exit":91,"left":[]}`},
		"silence":          {"cp-a", "", `{"exit":91,"left":[]}`},
	} {
		if err := os.WriteFile(filepath.Join(dir, "curl"), []byte("#!/bin/sh\nprintf '%s' '"+tc.says+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(seen)
		cmd := exec.Command("/bin/sh", "-c", "nodes="+shQuote(tc.nodes)+"\n"+script)
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "KUBEADM_EXIT=0"}
		cmd.Stdin = strings.NewReader(key)
		if out, err := cmd.CombinedOutput(); err != nil || string(out) != "K4ALL-RESULT "+tc.want+"\n" {
			t.Errorf("%s: %v, %q", name, err, bytes.ReplaceAll(out, []byte(key), []byte("KEY")))
		}
		if _, err := os.Stat(seen); (err == nil) != (tc.want == `{"exit":0}`) {
			t.Errorf("%s: kubeadm uploaded: %v", name, err == nil)
		}
	}
}

// Whoever makes a request opens the cluster: no role of the operator's
// gives that to somebody who is no cluster admin.
func TestNodeJoin_NoRoleForUsers(t *testing.T) {
	files, err := filepath.Glob("../../config/rbac/*.yaml")
	if err != nil || len(files) < 10 {
		t.Fatalf("%d roles: %v", len(files), err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "aggregate-to-") {
			t.Errorf("%s is added to a role of users", f)
		}
		if filepath.Base(f) != "role.yaml" && strings.Contains(string(raw), "nodejoinrequests") {
			t.Errorf("%s gives rights on join requests", f)
		}
	}
	// Without the role: no rights.
	l := newJoinLab(t)
	config := rest.CopyConfig(envtestConfig(t))
	config.Impersonate = rest.ImpersonationConfig{UserName: "editor", Groups: []string{"system:authenticated"}}
	editor, err := client.New(config, client.Options{Scheme: gateScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	err = editor.Create(context.Background(), &k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: "x"},
		Spec: k4allv1alpha1.NodeJoinRequestSpec{Role: "worker"}})
	if !apierrors.IsForbidden(err) {
		t.Errorf("an ordinary user: %v", err)
	}
	_ = l
}
