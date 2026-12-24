package hooks

import (
	"context"
	"fmt"
	"strconv"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TraefikHook computes Helm values (traefik/traefik chart) for k4all's
// ingress controller, from ingress.traefik of the ClusterConfig.
type TraefikHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
}

func NewTraefikHook(c client.Client, log logr.Logger) *TraefikHook {
	return &TraefikHook{client: c, log: log}
}

// traefikValuesRevision changes whenever PreInstall's values change for the
// same ClusterConfig. 1: the websecure read timeout (websecureReadTimeout,
// k4all-operator #138).
const traefikValuesRevision = "1"

// ValuesRevision implements ValuesRevisioner: every cluster applies Traefik
// again once after the operator upgrade (traefikValuesRevision).
func (h *TraefikHook) ValuesRevision() string { return traefikValuesRevision }

// websecureReadTimeoutPath is where Traefik's chart takes how long the HTTPS
// entry point may take to read a request, body included.
var websecureReadTimeoutPath = []string{"ports", "websecure", "transport", "respondingTimeouts", "readTimeout"}

// websecureReadTimeoutValue is that read timeout: as long as Hangar waits
// for a browser upload to CDI (12 h). Traefik v3's 60 s default (v2 had no
// limit) cut any upload longer than that with a 504: an ISO sent to CDI's
// upload proxy (syncUploadRoute), a large object to a Ceph object store.
// Traefik has no separate limit for the headers: they get the same 12 h,
// which bounds a stuck connection but is no defence against a client that
// sends its headers slowly on purpose.
const websecureReadTimeoutValue = "12h"

// websecureReadTimeout sets that read timeout in values, the hook's, unless
// release, the component's values in the ReleaseManifest, sets it: the
// engine layers the hook's values on the release's, so the hook leaves the
// key out for the release's to stay. componentOverrides, layered last, win
// over both.
func websecureReadTimeout(values, release map[string]interface{}) {
	if _, set, _ := unstructured.NestedFieldNoCopy(release, websecureReadTimeoutPath...); set {
		return
	}
	last := len(websecureReadTimeoutPath) - 1
	nested(values, websecureReadTimeoutPath[:last]...)[websecureReadTimeoutPath[last]] = websecureReadTimeoutValue
}

func (h *TraefikHook) PreInstall(ctx context.Context, _ string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec, values map[string]interface{}) (map[string]interface{}, error) {
	cfg := traefikConfig(config.Ingress)
	release, err := releaseValues(spec)
	if err != nil {
		return nil, err
	}
	websecureReadTimeout(values, release)

	service := nested(values, "service")
	nested(service, "labels")[traefikServiceLabel] = "traefik"
	serviceSpec := nested(service, "spec")
	nested(values, "ingressClass")["isDefaultClass"] = cfg.IsDefault

	if cfg.DedicatedIP != "" {
		serviceSpec["type"] = serviceTypeLoadBalancer
		serviceSpec["loadBalancerIP"] = cfg.DedicatedIP
		if kubeVIPIngressIP(config) != "" {
			// The host's kube-vip (lb_class_only) announces it, not MetalLB.
			serviceSpec["loadBalancerClass"] = kubeVIPLoadBalancer
		}
		return values, nil
	}

	nodeIP, err := nodeInternalIP(ctx, h.client)
	if err != nil {
		h.log.V(1).Info("could not detect cluster IP, skipping externalIPs", "error", err)
	} else {
		serviceSpec["externalIPs"] = []string{nodeIP}
	}

	if !cfg.IsDefault {
		serviceSpec["type"] = serviceTypeLoadBalancer
		if nodeIP != "" {
			serviceSpec["loadBalancerIP"] = nodeIP
		}
		return values, nil
	}

	// No dedicated IP: listen on the node's own ports. With kube-vip too:
	// there is no address for it to announce (a node's IP is that node's,
	// the API VIP is announced already), and on the control planes the
	// routes then answer on the API VIP as well.
	nested(values, "ports", "web")["hostPort"] = 80
	nested(values, "ports", "websecure")["hostPort"] = 443
	serviceSpec["type"] = "ClusterIP"
	// The new pod cannot bind the host ports while the old one holds them.
	rollingUpdate := nested(values, "updateStrategy", "rollingUpdate")
	rollingUpdate["maxUnavailable"] = 1
	rollingUpdate["maxSurge"] = 0

	return values, nil
}

// ClusterInputs implements ClusterInputs: without a dedicated IP, the
// Service's externalIPs (and loadBalancerIP when Traefik is not the default
// class) are the address of the node chosen (nodeInternalIP), so Traefik is
// applied again when that address changes. A cluster where operator v0.7.0
// published a worker's address gets the control plane's at the upgrade
// (#103).
func (h *TraefikHook) ClusterInputs(ctx context.Context, _ k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec) (string, error) {
	if traefikConfig(config.Ingress).DedicatedIP != "" {
		return "", nil
	}
	return ingressNodeInputs(ctx, h.client)
}

// kubeVIPIngressIP is the ingress IP the host's kube-vip announces, through
// the kube-vip LoadBalancer class: ingress.traefik.dedicatedIP when HA is
// kube-vip. "" otherwise.
func kubeVIPIngressIP(config k4allv1alpha1.ClusterConfigSpec) string {
	if config.Cluster.HA.Type != haTypeKubeVIP {
		return ""
	}
	return traefikConfig(config.Ingress).DedicatedIP
}

// traefikConfig returns ingress.traefik, or its zero value when it is absent.
func traefikConfig(ingress k4allv1alpha1.IngressConfig) k4allv1alpha1.TraefikIngressConfig {
	if ingress.Traefik != nil {
		return *ingress.Traefik
	}
	return k4allv1alpha1.TraefikIngressConfig{}
}

// traefikServiceLabel is the label PreInstall gives Traefik's Service.
const traefikServiceLabel = "k4all-ingress"

// RunningTraefikSettings reads back, from the Service and the IngressClass of
// the Traefik that runs, the ingress.traefik they were made with (PreInstall);
// nil when k4all's Traefik does not run.
func RunningTraefikSettings(ctx context.Context, c client.Reader) (*k4allv1alpha1.TraefikIngressConfig, error) {
	services := &corev1.ServiceList{}
	if err := c.List(ctx, services, client.MatchingLabels{traefikServiceLabel: "traefik"}); err != nil {
		return nil, fmt.Errorf("list Traefik's Services: %w", err)
	}
	if len(services.Items) == 0 {
		return nil, nil
	}
	settings := &k4allv1alpha1.TraefikIngressConfig{}
	// Without a dedicated IP the Service has the node's as externalIPs, and
	// in loadBalancerIP too when it is a LoadBalancer.
	if spec := services.Items[0].Spec; spec.Type == corev1.ServiceTypeLoadBalancer && len(spec.ExternalIPs) == 0 {
		settings.DedicatedIP = spec.LoadBalancerIP
	}
	name, err := traefikClass(ctx, c)
	if err != nil || name == "" {
		return settings, err
	}
	class := &networkingv1.IngressClass{}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
		return nil, fmt.Errorf("read the IngressClass %s: %w", name, err)
	}
	settings.IsDefault, _ = strconv.ParseBool(class.Annotations[networkingv1.AnnotationIsDefaultIngressClass])
	return settings, nil
}

// nested returns the map at path inside values, creating missing levels.
func nested(values map[string]interface{}, path ...string) map[string]interface{} {
	cur := values
	for _, key := range path {
		next, ok := cur[key].(map[string]interface{})
		if !ok {
			next = make(map[string]interface{})
			cur[key] = next
		}
		cur = next
	}
	return cur
}
