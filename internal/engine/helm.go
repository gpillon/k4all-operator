package engine

import (
	"context"
	"crypto/tls"
	goerrors "errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/cli"
	"helm.sh/helm/v3/pkg/downloader"
	"helm.sh/helm/v3/pkg/getter"
	"helm.sh/helm/v3/pkg/registry"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/repo"
	"helm.sh/helm/v3/pkg/storage/driver"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/rest"
	"oras.land/oras-go/v2/registry/remote/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// HelmInstaller manages Helm chart installations using the Helm Go SDK.
type HelmInstaller struct {
	client     client.Client // for the CRDs of a chart (applyCRDs)
	crdsWait   time.Duration // crdsEstablishedWait
	restConfig *rest.Config
	log        logr.Logger
	cacheDir   string
	retries    retries
	egress     *egress.Source // the environment's proxies when nil
	// configFor builds the Helm action configuration of a namespace.
	configFor func(namespace string) (*action.Configuration, error)
	// fieldManager is the field manager of this operator's Helm writes, and
	// revisionWriter tells which field manager wrote a revision of a release
	// (checkTakeover).
	fieldManager   string
	revisionWriter func(ctx context.Context, namespace string, rel *release.Release) (string, error)
}

func NewHelmInstaller(restConfig *rest.Config, log logr.Logger) *HelmInstaller {
	cacheDir := filepath.Join(os.TempDir(), "k4all-helm-cache")
	_ = os.MkdirAll(cacheDir, 0o755)
	h := &HelmInstaller{
		restConfig: restConfig,
		log:        log,
		cacheDir:   cacheDir,
		crdsWait:   crdsEstablishedWait,
		retries:    downloadRetries,
	}
	h.configFor = h.actionConfig
	h.fieldManager = fieldManagerOf(restConfig)
	h.revisionWriter = secretCreator(restConfig)
	return h
}

// RunningVersion returns the chart version of the Helm release's last
// deployed revision: what runs, also after a failed upgrade. A release with
// no deployed revision (none, or a failed first install) is not installed.
// A deployed revision is ready: helm --wait waited for it.
func (h *HelmInstaller) RunningVersion(_ context.Context, name, namespace string) (string, bool, error) {
	cfg, err := h.configFor(namespace)
	if err != nil {
		return "", false, fmt.Errorf("helm action config: %w", err)
	}
	rel, err := cfg.Releases.Deployed(name)
	if goerrors.Is(err, driver.ErrReleaseNotFound) || goerrors.Is(err, driver.ErrNoDeployedReleases) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("helm release %s/%s: %w", namespace, name, err)
	}
	return rel.Chart.Metadata.Version, true, nil
}

// Reconcile installs or upgrades the release. With wait it returns only once
// the release's resources are ready (used for intermediate upgradePath steps).
// A release this operator did not write last is upgraded only when values
// drop none of its values, or allowValuesDrop allows it (checkTakeover);
// nothing is done to it otherwise, not even the recovery of a pending
// revision. It returns the workloads of the release it wrote
// (releaseWorkloads), for the rollout that follows. before is asked with what
// the upgrade of an installed release is about to write (BeforeApply). The CRDs
// in the chart's crds/ are applied before that (applyCRDs): an upgrade with
// objects of a new kind can only be rendered when the kind is served. crdsLeft
// is told which of them somebody else owns.
func (h *HelmInstaller) Reconcile(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, values map[string]interface{}, wait bool,
	allowValuesDrop func(revision int) bool, before LookAhead, crdsLeft func(string),
) ([]k4allv1alpha1.WorkloadReference, error) {
	cfg, err := h.actionConfig(spec.Namespace)
	if err != nil {
		return nil, fmt.Errorf("helm action config: %w", err)
	}
	if err := h.checkTakeover(ctx, cfg, name, spec.Namespace, values, allowValuesDrop); err != nil {
		return nil, err
	}
	if err := h.recoverPendingRelease(cfg, name, time.Now()); err != nil {
		return nil, err
	}

	chartPath, err := h.pullChart(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("pull chart: %w", err)
	}

	ch, err := loader.Load(chartPath)
	if err != nil {
		return nil, fmt.Errorf("load chart %s: %w", chartPath, err)
	}

	_, running, err := h.getRelease(cfg, name)
	if err != nil {
		return nil, err
	}
	left, err := h.applyCRDs(ctx, name, spec, chartPath, values, running)
	if err != nil {
		return nil, err
	}
	if left != "" {
		h.log.Info("CRDs of the chart left alone, others own them", "name", name, "version", spec.Version, "crds", left)
		if crdsLeft != nil {
			crdsLeft(left)
		}
	}

	if before != nil {
		objects, err := h.upgradeWrites(ctx, cfg, name, spec, chartPath, values)
		if err != nil {
			h.log.Info("what the upgrade would write cannot be rendered", "name", name, "error", err.Error())
		} else if objects != nil {
			if err := before(ctx, spec, objects); err != nil {
				return nil, err
			}
		}
	}

	if err := h.installOrUpgrade(ctx, cfg, name, spec, ch, values, wait); err != nil {
		return nil, err
	}
	return h.releaseWorkloads(cfg, name, spec.Namespace)
}

// upgradeWrites are the objects that an upgrade of the release would write: a
// dry run of it, with the lookups of the chart in the cluster. nil when the
// release is not installed. It loads the chart anew, as Helm changes the one it
// renders.
func (h *HelmInstaller) upgradeWrites(
	ctx context.Context, cfg *action.Configuration, name string, spec k4allv1alpha1.ComponentSpec, chartPath string,
	values map[string]interface{},
) ([]unstructured.Unstructured, error) {
	installed, _, err := h.getRelease(cfg, name)
	if err != nil || !installed {
		return nil, err
	}
	ch, err := loader.Load(chartPath)
	if err != nil {
		return nil, err
	}
	upgrade := action.NewUpgrade(cfg)
	upgrade.Namespace = spec.Namespace
	upgrade.DryRunOption = "server"
	rel, err := upgrade.RunWithContext(ctx, name, ch, NormalizeHelmValues(values))
	if err != nil {
		return nil, err
	}
	return decodeMultiDoc([]byte(rel.Manifest))
}

// releaseWorkloads names the workloads in the rendered manifest of the
// release's last revision: what the install or upgrade that just ended
// wrote. The resources of the chart's hooks are not in it: Helm waits for
// the hooks' Jobs itself, in the install or upgrade.
func (h *HelmInstaller) releaseWorkloads(
	cfg *action.Configuration, name, namespace string,
) ([]k4allv1alpha1.WorkloadReference, error) {
	last, err := cfg.Releases.Last(name)
	if err != nil {
		return nil, fmt.Errorf("read helm release %s/%s after its apply: %w", namespace, name, err)
	}
	return helmWorkloads(last.Manifest, namespace), nil
}

// installOrUpgrade installs the release, or upgrades it when it exists, with
// values in the types Helm's schema check takes (NormalizeHelmValues): the
// one path that hands values to Helm.
func (h *HelmInstaller) installOrUpgrade(
	ctx context.Context, cfg *action.Configuration, name string, spec k4allv1alpha1.ComponentSpec,
	ch *chart.Chart, values map[string]interface{}, wait bool,
) error {
	values = NormalizeHelmValues(values)
	installed, currentVersion, err := h.getRelease(cfg, name)
	if err != nil {
		return err
	}

	if !installed {
		h.log.Info("installing helm release", "name", name, "namespace", spec.Namespace, "version", spec.Version)
		install := action.NewInstall(cfg)
		install.ReleaseName = name
		install.Namespace = spec.Namespace
		install.CreateNamespace = true
		install.Wait = wait
		install.Timeout = 10 * time.Minute
		_, err = install.RunWithContext(ctx, ch, values)
		return err
	}

	if currentVersion == spec.Version {
		h.log.V(1).Info("helm release already at desired version", "name", name, "version", spec.Version)
	}

	h.log.Info("upgrading helm release", "name", name, "namespace", spec.Namespace,
		"from", currentVersion, "to", spec.Version)
	upgrade := action.NewUpgrade(cfg)
	upgrade.Namespace = spec.Namespace
	upgrade.Wait = wait
	upgrade.Timeout = 10 * time.Minute
	upgrade.MaxHistory = 3
	_, err = upgrade.RunWithContext(ctx, name, ch, values)
	return err
}

func (h *HelmInstaller) Uninstall(ctx context.Context, name, namespace string) error {
	cfg, err := h.actionConfig(namespace)
	if err != nil {
		return err
	}

	installed, _, err := h.getRelease(cfg, name)
	if err != nil {
		return err
	}
	if !installed {
		return nil
	}

	h.log.Info("uninstalling helm release", "name", name, "namespace", namespace)
	uninstall := action.NewUninstall(cfg)
	uninstall.Timeout = 5 * time.Minute
	_, err = uninstall.Run(name)
	return err
}

// ErrHelmReleaseBusy says a release's last revision is pending and too recent
// to be taken as left by a stopped operator: an operation may still hold it.
var ErrHelmReleaseBusy = goerrors.New("a helm operation on the release is in progress")

// pendingReleaseGrace is how old a pending revision must be before the
// operator takes it as left by an operator process that stopped in the middle
// of the operation. Only the leader runs Helm on these releases, one
// reconcile at a time and synchronously; the grace covers a previous leader
// still finishing its last call during a hand-over.
const pendingReleaseGrace = time.Minute

// recoverPendingRelease clears a last revision left pending-install,
// pending-upgrade or pending-rollback by an operator process that stopped in
// the middle of it (deleted by k4all's CRI-O bridge handover on a fresh
// install, OOM-killed, or rebooted with its node), on which Helm refuses every
// install or upgrade with "another operation is in progress". Nothing is
// uninstalled: an uninstall would delete what the operation created, CRDs
// and their objects included.
//   - No deployed revision (a first install): only the stuck release record is
//     deleted; the install that follows adopts the objects that already carry
//     this release's Helm ownership metadata.
//   - A deployed revision: the release is rolled back to it; the upgrade that
//     follows goes on from there.
//
// A pending revision younger than pendingReleaseGrace is left alone and
// reported with ErrHelmReleaseBusy.
func (h *HelmInstaller) recoverPendingRelease(cfg *action.Configuration, name string, now time.Time) error {
	last, err := cfg.Releases.Last(name)
	if goerrors.Is(err, driver.ErrReleaseNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("helm release %s: %w", name, err)
	}
	if last.Info == nil || !last.Info.Status.IsPending() {
		return nil
	}
	if started := last.Info.LastDeployed.Time; now.Sub(started) < pendingReleaseGrace {
		// The time it started, not how long ago: the error is the
		// component's message while it waits, and a message that changes
		// with the clock is a new status at every reconcile, which starts
		// the next one at once.
		return fmt.Errorf("helm release %s: revision %d is %s since %s: %w",
			name, last.Version, last.Info.Status, started.UTC().Format(time.RFC3339), ErrHelmReleaseBusy)
	}

	deployed, err := cfg.Releases.Deployed(name)
	switch {
	case goerrors.Is(err, driver.ErrNoDeployedReleases) || goerrors.Is(err, driver.ErrReleaseNotFound):
		h.log.Info("helm release left pending by an operator that stopped during the operation: "+
			"deleting its stuck record, the install adopts what it created",
			"name", name, "revision", last.Version, "status", last.Info.Status)
		if _, err := cfg.Releases.Delete(name, last.Version); err != nil {
			return fmt.Errorf("delete the stuck revision %d of helm release %s: %w", last.Version, name, err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("helm release %s: %w", name, err)
	}

	h.log.Info("helm release left pending by an operator that stopped during the operation: "+
		"rolling it back to its last deployed revision",
		"name", name, "revision", last.Version, "status", last.Info.Status, "deployed", deployed.Version)
	// Helm's own state for an operation that did not finish: the history
	// then shows what happened, and the rollback is the last revision.
	last.Info.Status = release.StatusFailed
	last.Info.Description = "left pending by an operator that stopped during it; marked failed by k4all-operator"
	if err := cfg.Releases.Update(last); err != nil {
		return fmt.Errorf("mark the stuck revision %d of helm release %s failed: %w", last.Version, name, err)
	}
	rollback := action.NewRollback(cfg)
	rollback.Version = deployed.Version
	rollback.Timeout = 10 * time.Minute
	rollback.MaxHistory = 3
	if err := rollback.Run(name); err != nil {
		return fmt.Errorf("roll back helm release %s to revision %d: %w", name, deployed.Version, err)
	}
	return nil
}

func (h *HelmInstaller) getRelease(cfg *action.Configuration, name string) (installed bool, version string, err error) {
	status := action.NewStatus(cfg)
	rel, err := status.Run(name)
	if err != nil {
		if err == driver.ErrReleaseNotFound {
			return false, "", nil
		}
		return false, "", err
	}
	return true, rel.Chart.Metadata.Version, nil
}

// pullChart downloads and untars the chart into the cache dir. Helm v3 pull
// actions do not accept a context, so a download cannot be cancelled; the
// waits between its tries (retries) can.
func (h *HelmInstaller) pullChart(ctx context.Context, spec k4allv1alpha1.ComponentSpec) (string, error) {
	if spec.Type == k4allv1alpha1.ComponentTypeHelmOCI {
		return h.pullOCI(ctx, spec)
	}
	return h.pullFromRepo(ctx, spec)
}

// pullFromRepo does what action.Pull does, which has getters of its own: here
// each request, for the index and for the chart, is retried.
func (h *HelmInstaller) pullFromRepo(ctx context.Context, spec k4allv1alpha1.ComponentSpec) (string, error) {
	settings := cli.New()
	settings.RepositoryCache = h.cacheDir
	settings.RepositoryConfig = filepath.Join(h.cacheDir, "repositories.yaml")
	// Helm's own transport, but for the proxy. A chart must arrive as it is
	// packed: with compression Go would unpack it on the way.
	transport := h.egress.Follow(&http.Transport{DisableCompression: true})
	defer transport.CloseIdleConnections()
	getters := h.retries.getters(ctx, getter.All(settings, getter.WithTransport(transport)), h.egress)

	chartURL, err := repo.FindChartInRepoURL(spec.Repo, spec.Chart, spec.Version, "", "", "", getters)
	if err != nil {
		return "", fmt.Errorf("find chart %s: %w", spec.Chart, err)
	}

	chartDir := filepath.Join(h.cacheDir, spec.Chart)
	_ = os.RemoveAll(chartDir)
	h.cleanTgzFiles(spec.Chart)

	chartDownloader := downloader.ChartDownloader{
		Out:              io.Discard,
		Verify:           downloader.VerifyNever,
		Getters:          getters,
		RepositoryConfig: settings.RepositoryConfig,
		RepositoryCache:  settings.RepositoryCache,
	}
	archive, _, err := chartDownloader.DownloadTo(chartURL, spec.Version, h.cacheDir)
	if err != nil {
		return "", fmt.Errorf("pull chart %s: %w", spec.Chart, err)
	}
	defer func() { _ = os.Remove(archive) }()
	if err := chartutil.ExpandFile(h.cacheDir, archive); err != nil {
		return "", fmt.Errorf("unpack chart %s: %w", spec.Chart, err)
	}
	return chartDir, nil
}

func (h *HelmInstaller) pullOCI(ctx context.Context, spec k4allv1alpha1.ComponentSpec) (string, error) {
	ref := spec.Repo
	if !strings.HasPrefix(ref, "oci://") {
		ref = "oci://" + ref
	}

	registryClient, err := registry.NewClient(
		registry.ClientOptEnableCache(true),
		// What Helm makes itself, but for the proxy.
		registry.ClientOptHTTPClient(&http.Client{
			Transport: &plainFallback{base: retry.NewTransport(h.egress.Transport())}}),
	)
	if err != nil {
		return "", fmt.Errorf("create OCI registry client: %w", err)
	}

	pull := action.NewPullWithOpts(action.WithConfig(&action.Configuration{}))
	pull.Version = spec.Version
	pull.DestDir = h.cacheDir
	pull.Settings = cli.New()
	pull.SetRegistryClient(registryClient)
	pull.Untar = true
	pull.UntarDir = h.cacheDir

	chartName := filepath.Base(spec.Repo)
	chartDir := filepath.Join(h.cacheDir, chartName)
	h.cleanTgzFiles(chartName)

	// The registry client asks again itself after a 429 or 5xx, five times
	// (oras retry.DefaultPolicy): what is left here is a network that failed.
	err = h.retries.do(ctx, func() error {
		_ = os.RemoveAll(chartDir)
		_, err := pull.Run(ref)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("pull OCI chart %s: %w", ref, h.egress.Explain(ctx, ref, err))
	}

	return chartDir, nil
}

// plainFallback asks a registry that answers without TLS over http, as Helm's
// own transport does, which is not exported (registry.fallbackTransport).
type plainFallback struct {
	base  http.RoundTripper
	plain atomic.Bool
}

func (f *plainFallback) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.plain.Load() {
		r.URL.Scheme = "http"
		return f.base.RoundTrip(r)
	}
	answer, err := f.base.RoundTrip(r)
	var noTLS tls.RecordHeaderError
	if r.URL.Scheme == "https" && goerrors.As(err, &noTLS) && string(noTLS.RecordHeader[:]) == "HTTP/" {
		f.plain.Store(true)
		r.URL.Scheme = "http"
		return f.base.RoundTrip(r)
	}
	return answer, err
}

func (h *HelmInstaller) actionConfig(namespace string) (*action.Configuration, error) {
	flags := genericclioptions.NewConfigFlags(false)
	flags.WrapConfigFn = func(_ *rest.Config) *rest.Config {
		return h.restConfig
	}
	flags.Namespace = &namespace

	cfg := new(action.Configuration)
	if err := cfg.Init(flags, namespace, "secrets", func(format string, v ...interface{}) {
		h.log.V(1).Info(fmt.Sprintf(format, v...))
	}); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (h *HelmInstaller) cleanTgzFiles(chartName string) {
	pattern := filepath.Join(h.cacheDir, chartName+"-*.tgz")
	matches, _ := filepath.Glob(pattern)
	for _, m := range matches {
		_ = os.Remove(m)
	}
}
