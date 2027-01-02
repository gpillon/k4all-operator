/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
	"github.com/gpillon/k4all-operator/internal/external"
)

// The join volume: a small filesystem with one file, which the installer of
// k4all reads. The format of the file is k4all's: docs/join-volume.md of
// gpillon/k4all describes it, and testdata/join-volume has the same files as
// the tests of the installer.
const (
	joinVolumeVersion = 1
	joinVolumeLabel   = "K4ALLNODE"
)

type joinVolume struct {
	Version int                               `json:"version"`
	Release string                            `json:"release"`
	Role    string                            `json:"role"`
	Name    string                            `json:"name,omitempty"`
	Disk    string                            `json:"disk"`
	Network *k4allv1alpha1.NodeProfileNetwork `json:"network,omitempty"`
	User    k4allv1alpha1.NodeProfileUser     `json:"user"`
	Join    joinVolumeJoin                    `json:"join"`
}

type joinVolumeJoin struct {
	Endpoint       string   `json:"endpoint"`
	Token          string   `json:"token"`
	CACertHashes   []string `json:"caCertHashes"`
	CertificateKey string   `json:"certificateKey,omitempty"`
	ExpiresAt      string   `json:"expiresAt"`
}

// joinVolumeFile is node.json of a request with the form profile.
func joinVolumeFile(spec k4allv1alpha1.NodeJoinRequestSpec, release string, target joinTarget, token, certificateKey string, expires time.Time) ([]byte, error) {
	data, err := json.MarshalIndent(joinVolume{
		Version: joinVolumeVersion, Release: release, Role: spec.Role,
		Name: spec.Profile.Name, Disk: spec.Profile.Disk, Network: spec.Profile.Network, User: spec.Profile.User,
		Join: joinVolumeJoin{Endpoint: target.endpoint, Token: token, CACertHashes: target.caHashes,
			CertificateKey: certificateKey, ExpiresAt: expires.UTC().Format(time.RFC3339)},
	}, "", "  ")
	return append(data, '\n'), err
}

// checkProfile says what the CRD's patterns cannot see, before a token
// exists. "" is good.
func checkProfile(p *k4allv1alpha1.NodeProfile) string {
	if p == nil {
		return "The request has no answers for the installer"
	}
	return checkAnswers(p)
}

// checkAnswers is checkProfile for the answers of the installer in the field
// where.
func checkAnswers(p *k4allv1alpha1.NodeProfile) string {
	if strings.Contains(p.Disk, "..") {
		return "The disk of the request is no path of a disk"
	}
	if strings.HasPrefix(p.Name, "localhost") { // the installer refuses it too
		return "The name of the node is the one that every machine has for itself"
	}
	n := p.Network
	if n == nil || (n.Address == "" && n.Gateway == "" && len(n.DNS) == 0) {
		return ""
	}
	address, err := netip.ParsePrefix(n.Address)
	if err != nil || !address.Addr().Is4() || address.Bits() < 1 || address.Bits() > 30 || !isHostOf(address, address.Addr()) {
		return "The fixed address is no IPv4 address of a machine with its prefix, such as 192.0.2.20/24"
	}
	gateway, err := netip.ParseAddr(n.Gateway)
	if err != nil || !gateway.Is4() || !isHostOf(address, gateway) || gateway == address.Addr() {
		return "The gateway is no other address in the network of the fixed address"
	}
	if len(n.DNS) == 0 {
		return "A fixed address needs a DNS server"
	}
	for _, server := range n.DNS {
		if a, err := netip.ParseAddr(server); err != nil || !a.Is4() {
			return "The DNS servers have something else than IPv4 addresses"
		}
	}
	return ""
}

// isHostOf: an IPv4 address in the network that a machine can have, so not the
// first (the network itself) and not the last (the broadcast address).
func isHostOf(network netip.Prefix, a netip.Addr) bool {
	return network.Contains(a) && a != network.Masked().Addr() && network.Contains(a.Next())
}

// clusterOSRelease is the release of k4all whose OS image the nodes run: the
// one that a new node is installed with. While the nodes have more than one,
// it is "", with all of them and their nodes. A node that is not Ready counts
// only while an upgrade is under way: one that is gone for good, on an older
// release, must not stop the machine that takes its place. An external node
// runs no release: its annotation is the operator's (markExternal).
func (r *NodeJoinReconciler) clusterOSRelease(ctx context.Context) (string, []string, error) {
	nodes := &corev1.NodeList{}
	if err := r.reader().List(ctx, nodes); err != nil {
		return "", nil, err
	}
	upgrade := &k4allv1alpha1.ClusterUpgrade{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, upgrade); client.IgnoreNotFound(err) != nil {
		return "", nil, err
	}
	k4all, _ := external.Split(nodes.Items)
	counted := slices.DeleteFunc(slices.Clone(k4all), func(n corev1.Node) bool { return !nodeReady(&n) })
	if len(counted) == 0 || upgradeBusy(upgrade, counted) != "" {
		counted = k4all
	}
	running := map[string][]string{}
	for i := range counted {
		if release := counted[i].Annotations[k4allv1alpha1.NodeReleaseAnnotation]; release != "" {
			running[release] = append(running[release], counted[i].Name)
		}
	}
	releases := make([]string, 0, len(running))
	for release, names := range running {
		if len(running) == 1 {
			return release, []string{release}, nil
		}
		sort.Strings(names)
		if len(names) > 3 {
			names = append(names[:3], fmt.Sprintf("%d more", len(names)-3))
		}
		releases = append(releases, fmt.Sprintf("%s (%s)", release, strings.Join(names, ", ")))
	}
	sort.Strings(releases)
	return "", releases, nil
}

// joinVolumeSince is the first release whose installer reads the join volume,
// its candidates too.
const joinVolumeSince = "v2.8.6-0"

// profileReady checks a request with the form profile. A message means that
// the join cannot be opened: for good, or (wait) not yet.
func (r *NodeJoinReconciler) profileReady(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (release, message string, wait bool, err error) {
	if message = checkProfile(join.Spec.Profile); message != "" {
		return "", message + ". Nothing was made: make a new request.", false, nil
	}
	if message, err = r.nameTaken(ctx, join.Spec.Profile.Name); message != "" || err != nil {
		return "", message + " Nothing was made: make a new request.", false, err
	}
	release, message, wait, err = r.newNodeRelease(ctx)
	if order, ok := engine.CompareVersions(release, joinVolumeSince); ok && order < 0 {
		return "", fmt.Sprintf("The nodes run k4all %s, and its installer does not know the join volume: an unattended ISO of it would not read "+
			"the profile, and erase the first disk that it finds. Nothing was made. Upgrade the cluster to v2.8.6 or later first, or make a request "+
			"with the form %s.", release, k4allv1alpha1.NodeJoinCommand), false, nil
	}
	return release, message, wait, err
}

// nameTaken says that a new node cannot have the name, "" when it can.
// kubeadm refuses the name of a Ready node, but the disk of the new machine
// is erased by then. A name whose Node is not Ready is that of a machine that
// is installed again.
func (r *NodeJoinReconciler) nameTaken(ctx context.Context, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	node := &corev1.Node{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if !nodeReady(node) {
		return "", nil
	}
	return fmt.Sprintf("The cluster has a node %s already, and it is Ready: choose another name.", name), nil
}

// newNodeRelease is the release that a new node is installed with. A message
// means that there is none: for good, or (wait) not yet.
func (r *NodeJoinReconciler) newNodeRelease(ctx context.Context) (release, message string, wait bool, err error) {
	release, releases, err := r.clusterOSRelease(ctx)
	switch {
	case err != nil || release != "":
		return release, "", false, err
	case len(releases) == 0:
		return "", "No node says which release of k4all it runs (the annotation " + k4allv1alpha1.NodeReleaseAnnotation +
			"), so the release for the new node is not known. Nothing was made.", false, nil
	}
	return "", "The nodes run more than one release: " + strings.Join(releases, ", ") +
		". Waits until they run one: a new node gets the release of the cluster. When no upgrade is under way, upgrade the node that is " +
		"behind, or delete its Node if it is gone for good.", true, nil
}

// openMessage is the message of an open join that nobody uses yet. The
// release of the ISO for a join volume is the one in its node.json.
func (r *NodeJoinReconciler) openMessage(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (string, error) {
	where, expires := join.Status.SecretRef, *join.Status.ExpiresAt
	if join.Spec.Form != k4allv1alpha1.NodeJoinProfile {
		return joinWaits(join.Spec.Role, where, expires), nil
	}
	secret := &corev1.Secret{}
	if err := r.reader().Get(ctx, types.NamespacedName{Namespace: where.Namespace, Name: where.Name}, secret); apierrors.IsNotFound(err) {
		return fmt.Sprintf("The Secret %s/%s with the join volume was deleted. If nobody has the volume, delete this request and make a new one.",
			where.Namespace, where.Name), nil
	} else if err != nil {
		return "", err
	}
	volume := joinVolume{}
	if err := json.Unmarshal(secret.Data[k4allv1alpha1.NodeJoinVolumeFileKey], &volume); err != nil {
		return "", fmt.Errorf("read %s of the join volume", k4allv1alpha1.NodeJoinVolumeFileKey) // not err: it can quote the token
	}
	return joinProfileWaits(join, where, volume.Release, expires), nil
}

// joinProfileWaits is the message of an open join with a volume.
func joinProfileWaits(join *k4allv1alpha1.NodeJoinRequest, where *k4allv1alpha1.NodeJoinSecretReference, release string, expires metav1.Time) string {
	return fmt.Sprintf("Waits for the new %s until %s. Start it from the ISO of k4all %s, with the join volume as a second stick or disk: "+
		"the key %s of the Secret %s/%s. All of the disk %s is erased.", joinRoleName(join.Spec.Role), expires.UTC().Format(time.RFC3339), release,
		k4allv1alpha1.NodeJoinVolumeKey, where.Namespace, where.Name, join.Spec.Profile.Disk)
}

const isoSector = 2048

// joinVolumeImage is an ISO 9660 filesystem with the label K4ALLNODE and the
// one file node.json. A stick and a virtual machine's disk or CD drive take
// the same bytes, and Linux finds the label on each of them.
func joinVolumeImage(file []byte, made time.Time) []byte {
	const (
		descriptor = 16 // after the system area
		terminator = 17
		pathTableL = 18
		pathTableM = 19
		root       = 20
		content    = 21
		pathSize   = 10
	)
	sectors := content + (len(file)+isoSector-1)/isoSector
	const least = 32 // 64 KiB: some tools refuse a smaller disk
	sectors = max(sectors, least)
	image := make([]byte, sectors*isoSector)
	at := func(sector int) []byte { return image[sector*isoSector : (sector+1)*isoSector] }

	both32 := func(b []byte, v int) {
		binary.LittleEndian.PutUint32(b, uint32(v))  //nolint:gosec // below 1 MiB
		binary.BigEndian.PutUint32(b[4:], uint32(v)) //nolint:gosec // the same
	}
	both16 := func(b []byte, v uint16) {
		binary.LittleEndian.PutUint16(b, v)
		binary.BigEndian.PutUint16(b[2:], v)
	}
	made = made.UTC()
	record := func(name string, sector, size int, directory bool) []byte {
		length := 33 + len(name)
		length += length % 2
		b := make([]byte, length)
		b[0] = byte(length) //nolint:gosec // the names here are short
		both32(b[2:], sector)
		both32(b[10:], size)
		copy(b[18:], []byte{byte(made.Year() - 1900), byte(made.Month()), byte(made.Day()), //nolint:gosec // a date
			byte(made.Hour()), byte(made.Minute()), byte(made.Second()), 0}) //nolint:gosec // a time
		if directory {
			b[25] = 2
		}
		both16(b[28:], 1)
		b[32] = byte(len(name)) //nolint:gosec // the names here are short
		copy(b[33:], name)
		return b
	}

	d := at(descriptor)
	d[0] = 1
	copy(d[1:], "CD001\x01")
	copy(d[8:], fmt.Sprintf("%-32s%-32s", "LINUX", joinVolumeLabel))
	both32(d[80:], sectors)
	both16(d[120:], 1)
	both16(d[124:], 1)
	both16(d[128:], isoSector)
	both32(d[132:], pathSize)
	binary.LittleEndian.PutUint32(d[140:], pathTableL)
	binary.BigEndian.PutUint32(d[148:], pathTableM)
	copy(d[156:], record("\x00", root, isoSector, true))
	copy(d[190:], strings.Repeat(" ", 813-190))
	for _, date := range []int{813, 830, 847, 864} {
		copy(d[date:], strings.Repeat("0", 16))
	}
	d[881] = 1

	copy(at(terminator), "\xffCD001\x01")

	for sector, order := range map[int]binary.ByteOrder{pathTableL: binary.LittleEndian, pathTableM: binary.BigEndian} {
		b := at(sector)
		b[0] = 1
		order.PutUint32(b[2:], root)
		order.PutUint16(b[6:], 1)
	}

	entries := append(record("\x00", root, isoSector, true), record("\x01", root, isoSector, true)...)
	entries = append(entries, record("NODE.JSON;1", content, len(file), false)...)
	copy(at(root), entries)
	copy(image[content*isoSector:], file)
	return image
}
