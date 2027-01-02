package controller

import (
	"bytes"
	_ "embed" // the kickstart
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"text/template"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The kickstart of a machine that waits in Cloister. Cloister fills in the
// words @CLOISTER_URL@, @CLOISTER_CA@ and @CLOISTER_TOKEN@ when it gives it
// out. The format of joinNode is k4all's (docs/join-volume.md).
//
//go:embed nodejoin_kickstart.tmpl
var machineKickstartText string

var machineKickstartTemplate = template.Must(template.New("kickstart").Parse(machineKickstartText))

// cloisterWord begins each word that Cloister replaces.
const cloisterWord = "@CLOISTER_"

// What may stand in a kickstart. A person typed these values, or a machine or
// a release named them; the CRD checks some of them too, but a kickstart erases
// a disk, so nothing gets in that was not checked here. None of the patterns
// has a line break, a quote or a backslash.
var (
	ksName      = regexp.MustCompile(`\A[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?\z`)
	ksDisk      = regexp.MustCompile(`\A/dev/disk/by-(id|path)/[A-Za-z0-9][A-Za-z0-9+=@_.:-]*\z`)
	ksInterface = regexp.MustCompile(`\A([A-Za-z0-9][A-Za-z0-9_.-]{0,14}|[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){5})\z`)
	ksSSHKey    = regexp.MustCompile(`\A(ssh|ecdsa|sk-ssh|sk-ecdsa)-[A-Za-z0-9@.-]+ [A-Za-z0-9+/]+={0,3}( [A-Za-z0-9@._+:/ -]*)?\z`)
	ksPassword  = regexp.MustCompile(`\A\$(y|6|5|2[aby])\$[A-Za-z0-9./$=,]{20,200}\z`)
	ksImage     = regexp.MustCompile(`\A[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+@sha256:[0-9a-f]{64}\z`)
	ksRequest   = regexp.MustCompile(`\A[a-z0-9.-]+\z`)
	ksToken     = regexp.MustCompile(`\A[a-z0-9]{6}\.[a-z0-9]{16}\z`)
	ksSerial    = regexp.MustCompile(`\A[^\x00-\x1f\x7f]*\z`)
	ksCertKey   = regexp.MustCompile(`\A[0-9a-f]{64}\z`)
	ksCAHash    = regexp.MustCompile(`\Asha256:[0-9a-f]{64}\z`)
)

// machineKickstart is the kickstart of a machine: image is the OS image of
// the cluster by its digest, card the network card of a fixed address. A control
// plane has a certificateKey, and a worker has none.
func machineKickstart(request, role string, m *k4allv1alpha1.NodeJoinHost, image, card string, target joinTarget, token, certificateKey string,
	expires time.Time) ([]byte, error) {
	switch {
	case role == k4allv1alpha1.NodeJoinWorker && certificateKey == "":
	case role == k4allv1alpha1.NodeJoinControl && kickstartValue(certificateKey, ksCertKey):
	default:
		return nil, errors.New("the role and the key of the cluster's certificates do not fit")
	}
	network, err := kickstartNetwork(m, card)
	if err != nil {
		return nil, err
	}
	user := "user --name=core --groups=wheel --lock"
	if m.User.PasswordHash != "" {
		user = "user --name=core --groups=wheel --iscrypted --password=" + m.User.PasswordHash
	} else if len(m.User.SSHKeys) == 0 {
		return nil, errors.New("the user core has no login")
	}
	for _, v := range []struct {
		what, value string
		pattern     *regexp.Regexp
	}{
		{"the name of the request", request, ksRequest},
		{"the path of the disk", m.Disk.Path, ksDisk},
		{"the serial number of the disk", m.Disk.Serial, ksSerial},
		{"the hash of the password", m.User.PasswordHash, ksPassword},
		{"the image of the release", image, ksImage},
		{"the address of the API server", target.endpoint, joinEndpointPattern},
		{"the token", token, ksToken},
	} {
		optional := v.pattern == ksPassword && v.value == ""
		if !optional && !kickstartValue(v.value, v.pattern) {
			return nil, fmt.Errorf("%s cannot stand in a kickstart", v.what)
		}
	}
	for _, key := range m.User.SSHKeys {
		if !kickstartValue(key, ksSSHKey) {
			return nil, errors.New("an SSH key cannot stand in a kickstart")
		}
	}
	for _, hash := range target.caHashes {
		if !kickstartValue(hash, ksCAHash) {
			return nil, errors.New("the hash of the cluster's CA cannot stand in a kickstart")
		}
	}
	if len(target.caHashes) == 0 || m.Disk.Size.Value() <= 0 {
		return nil, errors.New("the hash of the cluster's CA or the size of the disk is missing")
	}

	// Without the release: the installer compares it with the tag of the
	// image, and an image that is named by its digest has none.
	addon, err := json.MarshalIndent(map[string]any{
		"networking": map[string]any{"firewalld": map[string]any{"enabled": false}},
		"joinNode": map[string]any{"version": joinVolumeVersion, "join": joinVolumeJoin{Endpoint: target.endpoint, Token: token,
			CACertHashes: target.caHashes, CertificateKey: certificateKey, ExpiresAt: expires.UTC().Format(time.RFC3339)}},
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	err = machineKickstartTemplate.Execute(&out, map[string]any{"Request": request, "Role": role, "User": user, "SSHKeys": m.User.SSHKeys,
		"Network": network, "Image": image, "Registry": registryOf(image), "Disk": m.Disk.Path, "Bytes": m.Disk.Size.Value(),
		// The machine named it: nothing of it is read by a shell.
		"Serial": base64.StdEncoding.EncodeToString([]byte(m.Disk.Serial)), "Addon": string(addon)})
	return out.Bytes(), err
}

// registryOf is the host of the registry that has image. Docker Hub answers under
// another name than the one in its images.
func registryOf(image string) string {
	host, _, _ := strings.Cut(image, "/")
	if host == "docker.io" {
		return "registry-1.docker.io"
	}
	return host
}

// kickstartValue: value has the pattern, and no word that Cloister would
// replace: in a key's comment it would put the token of the installation on
// the node.
func kickstartValue(value string, pattern *regexp.Regexp) bool {
	return pattern.MatchString(value) && !strings.Contains(value, cloisterWord)
}

// kickstartNetwork is the network line. The addresses are written anew from
// what was read, never as they were typed.
func kickstartNetwork(m *k4allv1alpha1.NodeJoinHost, card string) (string, error) {
	line := "network --bootproto=dhcp --device=" + card
	if address, gateway, dns, err := fixedAddress(m.Network); err != nil {
		return "", err
	} else if address.IsValid() {
		servers := make([]string, 0, len(dns))
		for _, server := range dns {
			servers = append(servers, server.String())
		}
		line = fmt.Sprintf("network --bootproto=static --device=%s --ip=%s --netmask=%s --gateway=%s --nameserver=%s",
			card, address.Addr(), netmask(address), gateway, strings.Join(servers, ","))
	}
	if !kickstartValue(card, ksInterface) {
		return "", errors.New("the network card cannot stand in a kickstart")
	}
	line += " --activate --onboot=on"
	if m.Name != "" {
		if !kickstartValue(m.Name, ksName) {
			return "", errors.New("the name of the node cannot stand in a kickstart")
		}
		line += " --hostname=" + m.Name
	}
	return line, nil
}

// installerNetwork is the fixed address for the kernel of the installer,
// which fetches its files with it. Nothing with DHCP. card is the name of the
// card, not its MAC address.
func installerNetwork(n *k4allv1alpha1.NodeProfileNetwork, card string) ([]string, error) {
	address, gateway, dns, err := fixedAddress(n)
	if err != nil || !address.IsValid() {
		return nil, err
	}
	if !kickstartValue(card, ksInterface) || strings.Contains(card, ":") {
		return nil, errors.New("the network card has no name that the kernel's command line takes")
	}
	arguments := []string{fmt.Sprintf("ip=%s::%s:%s::%s:none", address.Addr(), gateway, netmask(address), card)}
	for _, server := range dns {
		arguments = append(arguments, "nameserver="+server.String())
	}
	return arguments, nil
}

// fixedAddress reads the fixed address of a profile. The zero prefix: DHCP.
func fixedAddress(n *k4allv1alpha1.NodeProfileNetwork) (address netip.Prefix, gateway netip.Addr, dns []netip.Addr, err error) {
	if n == nil || n.Address == "" {
		return address, gateway, nil, nil
	}
	if address, err = netip.ParsePrefix(n.Address); err == nil {
		gateway, err = netip.ParseAddr(n.Gateway)
	}
	for _, server := range n.DNS {
		a, parseErr := netip.ParseAddr(server)
		err = errors.Join(err, parseErr)
		dns = append(dns, a)
	}
	if err != nil || !address.Addr().Is4() || !gateway.Is4() || len(dns) == 0 {
		return netip.Prefix{}, netip.Addr{}, nil, errors.New("the fixed address, its gateway or a DNS server cannot be read")
	}
	return address, gateway, dns, nil
}

func netmask(p netip.Prefix) string { return net.IP(net.CIDRMask(p.Bits(), 32)).String() }
