package hooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// cdiWaitRequeue is how soon Sync runs again while the upload proxy's route
// waits on CDI or Traefik (Waiting): on a new cluster, cdi-operator creates
// the proxy's Service shortly after the component is applied.
const cdiWaitRequeue = 30 * time.Second

const cdiAPIVersion, cdiKind = "cdi.kubevirt.io/v1beta1", "CDI"

var cdiKey = types.NamespacedName{Name: "cdi"}

// CDIHook lets the reconciler follow CDI's upgradePath: CDI, like KubeVirt,
// upgrades one minor version at a time. It also publishes CDI's upload proxy
// through k4all's ingress (syncUploadRoute), and gives the pods that import
// disk images the proxy of the ClusterConfig (MutateManifest).
type CDIHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
}

func NewCDIHook(c client.Client, log logr.Logger) *CDIHook {
	return &CDIHook{client: c, log: log}
}

// ValuesRevision implements ValuesRevisioner: every cluster applies CDI
// again once after the operator upgrade (virtApplyRevision).
func (h *CDIHook) ValuesRevision() string { return virtApplyRevision }

// RunningVersion reads the CDI CR, where cdi-operator reports the version it
// runs and the one it is rolling out.
func (h *CDIHook) RunningVersion(ctx context.Context) (string, bool, error) {
	return operatorCRVersion(ctx, h.client, cdiAPIVersion, cdiKind, cdiKey, "observedVersion", "targetVersion")
}

// TargetVersion implements engine.TargetReporter.
func (h *CDIHook) TargetVersion(ctx context.Context) (string, error) {
	return operatorCRTarget(ctx, h.client, cdiAPIVersion, cdiKind, cdiKey, "targetVersion")
}

// RolloutWaits and RolloutLimit implement RolloutReporter: cdi-operator
// replaces the apiserver, the controller and the upload proxy once it runs
// itself.
func (h *CDIHook) RolloutWaits(ctx context.Context, c client.Reader, version string) (string, bool) {
	return operatorCRWaits(ctx, c, cdiAPIVersion, cdiKind, cdiKey, "observedVersion", "targetVersion", version)
}

func (h *CDIHook) RolloutLimit(int) time.Duration { return 15 * time.Minute }

// Sync implements Syncer: at every reconcile of the installed CDI it keeps
// the upload proxy published (syncUploadRoute), so a cluster where CDI was
// installed before the operator did it gets the route without applying CDI
// again, and the route follows the ingress domain.
func (h *CDIHook) Sync(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	err := h.syncUploadRoute(ctx, cdiNamespace(spec), config)
	var waiting Waiting
	if errors.As(err, &waiting) {
		return cdiWaitRequeue, err
	}
	return 0, err
}

// Cleanup removes the upload proxy's route when CDI is uninstalled, in case
// CDI's namespace outlives it. The hook knows only the default namespace
// here: in another one, the namespace's deletion removes the route.
func (h *CDIHook) Cleanup(ctx context.Context, _ string, _ k4allv1alpha1.ClusterConfigSpec) error {
	return h.removeUploadRoute(ctx, cdiDefaultNamespace)
}

// cdiImportProxyPath is where the CDI CR has the proxy of the pods that
// import disk images; cdi-operator hands it on.
var cdiImportProxyPath = []string{"spec", "config", "importProxy"}

// Note implements Noter: who can read the user and password of the proxy
// that the imports go through, k4all's (spec.proxy) or an admin's own.
func (h *CDIHook) Note(ctx context.Context) string {
	live, found, err := getOperatorCR(ctx, h.client, cdiAPIVersion, cdiKind, cdiKey)
	if err != nil || !found {
		return ""
	}
	proxies, _, _ := unstructured.NestedMap(live.Object, cdiImportProxyPath...)
	for _, field := range []string{"HTTPProxy", "HTTPSProxy"} {
		if address, _ := proxies[field].(string); strings.Contains(address, "@") {
			return "The imports go through a proxy with a user and password (" + field + " of its importProxy), and every account of the " +
				"cluster can read them in the CDIConfig, that of any pod too"
		}
	}
	return ""
}

// MutatesManifest implements ManifestMutator: the CDI CR.
func (h *CDIHook) MutatesManifest(obj *unstructured.Unstructured) bool {
	gvk := obj.GroupVersionKind()
	return gvk.Group == "cdi.kubevirt.io" && gvk.Kind == cdiKind
}

// MutateManifest implements ManifestMutator. It folds spec.proxy of the
// ClusterConfig into the CDI CR about to be applied, as importProxy, but for
// what others set there (importProxy). What k4all had written and is not in
// the apply any more, the API server removes. The feature gates that the
// cluster has stay, as for a CR without a mutator.
func (h *CDIHook) MutateManifest(
	ctx context.Context, _ k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	desired, live *unstructured.Unstructured,
) error {
	if err := engine.KeepLiveEntries(desired, live); err != nil {
		return err
	}
	if _, patched, _ := unstructured.NestedFieldNoCopy(desired.Object, cdiImportProxyPath...); patched {
		return nil // by a patch of the component: the ReleaseManifest has the last word
	}
	settings, err := downloadSettings(ctx, h.client, config)
	if err != nil {
		return fmt.Errorf("CDI importProxy: %w", err)
	}
	fields := importProxy(settings, live)
	if fields == nil {
		return nil
	}
	if err := unstructured.SetNestedMap(desired.Object, fields, cdiImportProxyPath...); err != nil {
		return fmt.Errorf("CDI importProxy: %w", err)
	}
	return nil
}

// ClusterInputs implements ClusterInputs: what MutateManifest writes as
// importProxy, as a hash, since it can hold a password. So CDI is applied
// again when that changes. It is empty without a proxy, and when the one in
// the CR is an admin's: then no change of spec.proxy concerns CDI. A
// spec.proxy that names no proxy is an input as well: the apply says so in
// CDI's status, and changes nothing.
func (h *CDIHook) ClusterInputs(
	ctx context.Context, _ k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
) (string, error) {
	settings, err := downloadSettings(ctx, h.client, config)
	var wrong egress.AddressError
	if errors.As(err, &wrong) {
		return "importProxy: " + wrong.Error(), nil
	}
	if err != nil || !settings.FromClusterConfig() {
		return "", err
	}
	live, _, err := getOperatorCR(ctx, h.client, cdiAPIVersion, cdiKind, cdiKey)
	if err != nil {
		return "", err
	}
	fields := importProxy(settings, live)
	if len(fields) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "importProxy " + hex.EncodeToString(sum[:]), nil
}

// importProxy is what k4all applies as importProxy for settings, over live,
// the CDI CR in the cluster (nil: not there yet); nil leaves it out. A field
// that another manager set is not k4all's: it stays as it is. When k4all owns
// none of the proxies and somebody set one, they are all theirs, and k4all
// adds nothing: a proxy that they left out can be meant so.
func importProxy(settings egress.Settings, live *unstructured.Unstructured) map[string]interface{} {
	fields := map[string]interface{}{}
	if settings.FromClusterConfig() {
		fields = map[string]interface{}{"HTTPProxy": settings.HTTPProxy, "HTTPSProxy": settings.HTTPSProxy, "noProxy": settings.NoProxy}
	}
	var there map[string]interface{}
	if live != nil {
		there, _, _ = unstructured.NestedMap(live.Object, cdiImportProxyPath...)
	}
	owned := func(name ...string) bool {
		return appliedField(live, engine.FieldManager, append([]string{"f:spec", "f:config", "f:importProxy"}, name...)...)
	}
	ours, theirs := false, false
	for _, name := range []string{"HTTPProxy", "HTTPSProxy", "noProxy"} {
		if _, set := there[name]; set {
			if owned("f:" + name) {
				ours = true
			} else {
				theirs = true
				delete(fields, name)
			}
		}
		if fields[name] == "" {
			delete(fields, name)
		}
	}
	if theirs && !ours {
		clear(fields)
	}
	if len(fields) > 0 {
		return fields
	}
	for name := range there {
		// Left out of the apply, an importProxy that k4all made goes with all
		// that is in it: what others added stays only in an empty one.
		if owned() && !owned("f:"+name) {
			return fields
		}
	}
	return nil
}
