package controller

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/cert"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// What kubeadm knows of a join, by the names kubeadm gives it.
const (
	kubeSystemNamespace = "kube-system"
	// bootstrapUserPrefix, with a token's ID, is who asks the API server
	// with that token.
	bootstrapUserPrefix  = "system:bootstrap:"
	bootstrapTokenPrefix = "bootstrap-token-"
	// kubeadmCertsSecret is the certificates of the cluster, encrypted,
	// that a new control plane takes.
	kubeadmCertsSecret = "kubeadm-certs"
)

// joinEndpointPattern is the host and port of an API server. It goes into a
// command that root runs on the new node.
var joinEndpointPattern = regexp.MustCompile(`^[a-zA-Z0-9.:\[\]-]+$`)

// newBootstrapToken is a fresh bootstrap token, <id>.<secret>, and its ID.
func newBootstrapToken() (token, id string, err error) {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, 6+16)
	for i := range out {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			return "", "", err
		}
		out[i] = letters[n.Int64()]
	}
	id = string(out[:6])
	return id + "." + string(out[6:]), id, nil
}

// newCertificateKey is a fresh key for the uploaded certificates: 32 bytes,
// as kubeadm makes them.
func newCertificateKey() (string, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", err
	}
	return hex.EncodeToString(key), nil
}

// bootstrapTokenSecret is the Secret that `kubeadm token create` makes for
// a token. After expires the API server refuses it, also without the
// operator.
func bootstrapTokenSecret(token string, expires time.Time) *corev1.Secret {
	id, secret, _ := strings.Cut(token, ".")
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: bootstrapTokenPrefix + id},
		Type:       corev1.SecretTypeBootstrapToken,
		Data: map[string][]byte{
			"token-id":                       []byte(id),
			"token-secret":                   []byte(secret),
			"expiration":                     []byte(expires.UTC().Format(time.RFC3339)),
			"usage-bootstrap-authentication": []byte("true"),
			"usage-bootstrap-signing":        []byte("true"),
			"auth-extra-groups":              []byte("system:bootstrappers:kubeadm:default-node-token"),
			"description":                    []byte("NodeJoinRequest of the k4all operator"),
		},
	}
}

// errNoDiscovery: the cluster does not say where its API server is, as
// kubeadm leaves it for new nodes.
var errNoDiscovery = errors.New("the ConfigMap kube-public/cluster-info")

// joinTarget is where a new node finds the cluster, and how it knows it.
type joinTarget struct {
	endpoint string
	caHashes []string
}

// command is the `kubeadm join` for a token and, for a control plane, a
// certificate key: what `kubeadm token create --print-join-command` prints.
func (t joinTarget) command(token, certificateKey string) string {
	command := "kubeadm join " + t.endpoint + " --token " + token
	for _, hash := range t.caHashes {
		command += " --discovery-token-ca-cert-hash " + hash
	}
	if certificateKey != "" {
		command += " --control-plane --certificate-key " + certificateKey
	}
	return command
}

// readJoinTarget reads where a new node finds the cluster.
func readJoinTarget(ctx context.Context, c client.Reader) (joinTarget, error) {
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "kube-public", Name: "cluster-info"}, cm); apierrors.IsNotFound(err) {
		return joinTarget{}, fmt.Errorf("%w is missing", errNoDiscovery)
	} else if err != nil {
		return joinTarget{}, err
	}
	config, err := clientcmd.Load([]byte(cm.Data["kubeconfig"]))
	if err != nil {
		return joinTarget{}, fmt.Errorf("%w has no kubeconfig", errNoDiscovery)
	}
	for _, cluster := range config.Clusters {
		endpoint, https := strings.CutPrefix(cluster.Server, "https://")
		endpoint = strings.TrimSuffix(endpoint, "/")
		if !https || !joinEndpointPattern.MatchString(endpoint) {
			return joinTarget{}, fmt.Errorf("%w has no address of the API server", errNoDiscovery)
		}
		cas, err := cert.ParseCertsPEM(cluster.CertificateAuthorityData)
		if err != nil {
			return joinTarget{}, fmt.Errorf("%w has no CA certificate", errNoDiscovery)
		}
		target := joinTarget{endpoint: endpoint}
		for _, ca := range cas {
			sum := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
			target.caHashes = append(target.caHashes, "sha256:"+hex.EncodeToString(sum[:]))
		}
		return target, nil
	}
	return joinTarget{}, fmt.Errorf("%w names no cluster", errNoDiscovery)
}

// opensCertificates tells whether key opens what kubeadm uploaded (AES-GCM,
// the nonce first). It tries the CA's certificate, which is public.
func opensCertificates(data map[string][]byte, key string) bool {
	raw, err := hex.DecodeString(key)
	if err != nil {
		return false
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return false
	}
	sealed := data["ca.crt"]
	if len(sealed) <= gcm.NonceSize() {
		return false
	}
	_, err = gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], nil)
	return err == nil
}

// uploadHeld is the exit status of an upload that did not begin: etcd has a
// member without a control plane, or did not tell its members.
const uploadHeld = 91

// uploadScript is uploadCertificatesScript with the names of the control planes.
func (r *NodeJoinReconciler) uploadScript(ctx context.Context) (string, error) {
	list := &corev1.NodeList{}
	if err := r.reader().List(ctx, list); err != nil {
		return "", err
	}
	var names []string
	for i := range list.Items {
		if isControlPlane(&list.Items[i]) {
			names = append(names, list.Items[i].Name)
		}
	}
	return "nodes=" + shQuote(strings.Join(names, " ")) + "\n" + uploadCertificatesScript, nil
}

// uploadCertificatesScript uploads the certificates of the cluster from a
// control plane, encrypted with the key on its standard input. kubeadm gets
// the key in its configuration, on standard input too, and prints it: so
// the script says nothing but kubeadm's exit status.
//
// Before that it asks etcd for its members. Nothing in the API has them, and a
// member whose node is gone stops the join, on a machine that is erased by then.
// kubeadm gives a member the name of its Node. An etcd outside the cluster has
// no manifest here, and is not asked.
const uploadCertificatesScript = `set -u
IFS= read -r key || [ -n "$key" ] || { echo '` + runnerResultMarker + `{"exit":90}'; exit 0; }
if [ -e /etc/kubernetes/manifests/etcd.yaml ]; then
    pki=/etc/kubernetes/pki/etcd
    left=$(curl -s --noproxy '*' --max-time 10 --cacert $pki/ca.crt --cert $pki/peer.crt --key $pki/peer.key \
        -d '{"linearizable":true}' https://127.0.0.1:2379/v3/cluster/member/list 2>/dev/null |
        jq -c --arg nodes "$nodes" 'if (.members | length) == 0 then error("no members") else [.members[] |
            {id: .ID, name: (.name // ""), peer: (.peerURLs[0] // "")} |
            select(.name as $name | $nodes | split(" ") | index($name) == null)] end' 2>/dev/null)
    if [ "$left" != "[]" ]; then
        echo "` + runnerResultMarker + `{\"exit\":91,\"left\":${left:-[]}}"
        exit 0
    fi
fi
version=$(kubeadm version -o short 2>/dev/null)
status=0
printf '%s\n' 'apiVersion: kubeadm.k8s.io/v1beta4' 'kind: InitConfiguration' "certificateKey: $key" --- \
    'apiVersion: kubeadm.k8s.io/v1beta4' 'kind: ClusterConfiguration' "kubernetesVersion: $version" |
    kubeadm init phase upload-certs --upload-certs --kubeconfig /etc/kubernetes/admin.conf --config /dev/stdin >/dev/null 2>&1 ||
    status=$?
echo "` + runnerResultMarker + `{\"exit\":$status}"
`
