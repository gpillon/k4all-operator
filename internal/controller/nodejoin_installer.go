package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

// k4allReleases is where the files of k4all's releases are.
var k4allReleases = strings.Replace(k4allv1alpha1.DefaultUpgradeGraphURL, "/latest/download/upgrade-graph.json", "/download/", 1)

// installerFiles are the files that start the installer of k4all, by their
// place in it (docs/releasing.md of gpillon/k4all).
var installerFiles = []string{"images/install.img", "images/k4all_updates.img", "images/product.img",
	"images/pxeboot/initrd.img", "images/pxeboot/vmlinuz"}

var sha256Hex = regexp.MustCompile(`\A[0-9a-f]{64}\z`)

// installerList is what a release says of its installer: its
// installer-files.json.
type installerList struct {
	release, url, sha256 string
	image                string // the OS image, by its digest
	architectures        map[string][]string
}

// errNoInstaller: the release has no list, or one that cannot be used. It
// does not change by waiting.
var errNoInstaller = errors.New("no installer")

// InstallerLists reads the lists of the installer's files. It reaches GitHub
// as the rest of the operator does: through the proxy of its downloads, and
// with the CA certificates of its environment.
type InstallerLists struct {
	Client *http.Client   // one with a 30 s timeout, through Egress, when nil
	Egress *egress.Source // the proxies of the reads; the environment's when nil
	Base   string         // k4allReleases when empty
}

// get is the list for the OS image of a release. A cluster patch has none of
// its own: the graph of its release names the release whose image it keeps.
func (l *InstallerLists) get(ctx context.Context, release string) (*installerList, error) {
	data, url, err := l.read(ctx, release, "installer-files.json")
	if err == nil {
		return parseInstallerList(data, release, url)
	}
	if !errors.Is(err, errNoInstaller) {
		return nil, err
	}
	none := fmt.Errorf("%w: k4all %s has not published the files of its installer (releases before v2.8.6 have not)", errNoInstaller, release)
	data, _, err = l.read(ctx, release, "upgrade-graph.json")
	if errors.Is(err, errNoInstaller) {
		return nil, none
	} else if err != nil {
		return nil, err
	}
	graph, err := upgradegraph.Parse(data)
	if err != nil {
		return nil, none
	}
	found, ok := graph.Find(release)
	if !ok || !found.ClusterPatch || found.ImageRelease == release {
		return nil, none
	}
	if data, url, err = l.read(ctx, found.ImageRelease, "installer-files.json"); err != nil {
		if errors.Is(err, errNoInstaller) {
			return nil, none
		}
		return nil, err
	}
	return parseInstallerList(data, found.ImageRelease, url)
}

// read is one file of a release. errNoInstaller when the release has no such
// file.
func (l *InstallerLists) read(ctx context.Context, release, name string) ([]byte, string, error) {
	client, base := l.Client, l.Base
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second, Transport: l.Egress.Transport()}
	}
	if base == "" {
		base = k4allReleases
	}
	url := base + release + "/" + name
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, url, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, url, l.Egress.Explain(ctx, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, url, errNoInstaller
	default:
		return nil, url, l.Egress.Explain(ctx, url, fmt.Errorf("GET %s: %s", url, resp.Status))
	}
	const most = 4 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, most))
	return data, url, l.Egress.Explain(ctx, url, err)
}

func parseInstallerList(data []byte, release, url string) (*installerList, error) {
	var raw struct {
		Schema      int    `json:"schema"`
		Release     string `json:"release"`
		Image       string `json:"image"`
		IndexDigest string `json:"indexDigest"`
		Files       []struct {
			Architecture string `json:"architecture"`
			Path         string `json:"path"`
			SHA256       string `json:"sha256"`
		} `json:"files"`
	}
	bad := func(what string) error { return fmt.Errorf("%w: %s %s", errNoInstaller, url, what) }
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, bad("cannot be read")
	}
	sum := sha256.Sum256(data)
	list := &installerList{release: release, url: url, sha256: hex.EncodeToString(sum[:]),
		image: raw.Image + "@" + raw.IndexDigest, architectures: map[string][]string{}}
	switch {
	case raw.Schema != 1:
		return nil, bad("has a format that this operator does not know: update the operator")
	case raw.Release != release:
		return nil, bad("is not the list of " + release)
	case !ksImage.MatchString(list.image):
		return nil, bad("does not name the OS image by its digest")
	}
	for _, f := range raw.Files {
		if sha256Hex.MatchString(f.SHA256) {
			list.architectures[f.Architecture] = append(list.architectures[f.Architecture], f.Path)
		}
	}
	return list, nil
}

// has tells whether the list has all files for an architecture as Kubernetes
// names it.
func (l *installerList) has(architecture string) bool {
	files := l.architectures[map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[architecture]]
	for _, f := range installerFiles {
		if !slices.Contains(files, f) {
			return false
		}
	}
	return true
}
