package hooks

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// CDI's upload proxy takes the files that browsers (Hangar) and virtctl
// upload into DataVolumes. CDI's manifests give it a Service and no route,
// and CDI tells clients where it is only from an Ingress in its namespace
// whose backend is that Service (CDIConfig status.uploadProxyURL). k4all 1.x
// applied such an Ingress at install; k4all v2 publishes it here
// (gpillon/k4all-operator#138).
//
// The route ends TLS at Traefik, which then speaks HTTPS to the proxy. A
// passthrough route as in 1.x would hand the browser CDI's own certificate,
// which names only in-cluster hosts and is renewed every day, so the user
// would accept it again and again. Traefik checks a backend's certificate,
// and CDI's CA is in a ConfigMap key Traefik does not read
// (cdi-uploadproxy-signer-bundle, ca-bundle.crt), so the hop from Traefik to
// the proxy, inside the cluster, skips the check: a ServersTransport with
// insecureSkipVerify, named on the Service. That is what ingress-nginx did by
// default for an HTTPS backend.

const (
	// cdiDefaultNamespace is CDI's namespace when its component names none.
	cdiDefaultNamespace = "cdi"
	// cdiUploadProxy is the name of CDI's upload proxy Service, and of the
	// Ingress and the ServersTransport that publish it.
	cdiUploadProxy = "cdi-uploadproxy"
	// cdiUploadProxyPort is the Service's port, HTTPS.
	cdiUploadProxyPort = 443

	// serversTransportAnnotation names, on a Service, the ServersTransport
	// Traefik reaches it through, as <namespace>-<name>@kubernetescrd.
	serversTransportAnnotation = "traefik.ingress.kubernetes.io/service.serverstransport"
	// routerEntryPointsAnnotation and routerTLSAnnotation put an Ingress's
	// routes on Traefik's HTTPS entry point only, with TLS.
	routerEntryPointsAnnotation = "traefik.ingress.kubernetes.io/router.entrypoints"
	routerTLSAnnotation         = "traefik.ingress.kubernetes.io/router.tls"
	// traefikHTTPSEntryPoint is the k4all Traefik's HTTPS entry point.
	traefikHTTPSEntryPoint = "websecure"
)

var (
	serversTransportGVK = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "ServersTransport"}
	cdiConfigGVK        = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "CDIConfig"}
	cdiConfigKey        = types.NamespacedName{Name: "config"}
)

// cdiNamespace is where CDI runs.
func cdiNamespace(spec k4allv1alpha1.ComponentSpec) string {
	if spec.Namespace != "" {
		return spec.Namespace
	}
	return cdiDefaultNamespace
}

// uploadTransportRef is how a Service in ns names the ServersTransport
// cdi-uploadproxy of ns.
func uploadTransportRef(ns string) string {
	return ns + "-" + cdiUploadProxy + "@kubernetescrd"
}

// syncUploadRoute publishes CDI's upload proxy on
// cdi-uploadproxy.<ingress domain>, through k4all's Traefik:
//   - the ServersTransport cdi-uploadproxy and, on the proxy's Service, the
//     annotation that names it: how Traefik reaches the proxy, whichever
//     Ingress routes to it, so they come first;
//   - the Ingress cdi-uploadproxy, unless the admin chose another way
//     (uploadRouteTakenBy): then the hook removes its own. It takes over
//     the one k4all 1.x wrote (legacyUploadIngress).
//
// Without a Traefik IngressClass (a new cluster before Traefik, one restored
// from 1.x whose ingress-nginx still serves, one whose Traefik was removed)
// it only removes its own Ingress, which nothing serves, so CDI does not give
// its host to clients. Without an ingress IP it does nothing: there is no
// host to name, and its Ingress stays. It waits (Waiting) while CDI has not
// created the Service yet or Traefik's ServersTransport kind is not served.
// It never changes an Ingress, a ServersTransport or an annotation it did
// not write, but 1.x's Ingress.
func (h *CDIHook) syncUploadRoute(ctx context.Context, ns string, config k4allv1alpha1.ClusterConfigSpec) error {
	class, err := traefikClass(ctx, h.client)
	if err != nil {
		return err
	}
	if class == "" {
		h.log.V(1).Info("no Traefik IngressClass: CDI's upload proxy is not published")
		return h.removeUploadIngress(ctx, ns, "no Traefik IngressClass")
	}
	endpoint, err := readIngressEndpoint(ctx, h.client, config)
	if ingressIPUnknown(err) {
		h.log.V(1).Info("no ingress IP: CDI's upload proxy is not published", "reason", err.Error())
		return nil
	}
	if err != nil {
		return err
	}

	svc := &corev1.Service{}
	if err := h.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: cdiUploadProxy}, svc); err != nil {
		if apierrors.IsNotFound(err) {
			return Waiting{Reason: fmt.Sprintf("CDI has not created the Service %s/%s yet", ns, cdiUploadProxy)}
		}
		return fmt.Errorf("get Service %s/%s: %w", ns, cdiUploadProxy, err)
	}
	if err := h.ensureUploadTransport(ctx, ns); err != nil {
		if meta.IsNoMatchError(err) {
			return Waiting{Reason: "Traefik's ServersTransport kind is not served: CDI's upload proxy is not published"}
		}
		return err
	}
	if err := h.annotateUploadService(ctx, svc); err != nil {
		return err
	}

	takenBy, err := h.uploadRouteTakenBy(ctx, ns)
	if err != nil {
		return err
	}
	if takenBy != "" {
		return h.removeUploadIngress(ctx, ns, takenBy)
	}
	return h.ensureUploadIngress(ctx, ns, cdiUploadProxy+"."+endpoint.domain(), endpoint.className)
}

// ensureUploadTransport creates the ServersTransport cdi-uploadproxy in ns,
// or turns insecureSkipVerify back on in the one the operator wrote; the
// rest of its spec is left as it is. One the operator did not write is left
// alone. Its error is a NoMatch one when the cluster does not serve the
// kind.
func (h *CDIHook) ensureUploadTransport(ctx context.Context, ns string) error {
	st := &unstructured.Unstructured{}
	st.SetGroupVersionKind(serversTransportGVK)
	err := h.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: cdiUploadProxy}, st)
	switch {
	case apierrors.IsNotFound(err):
		st = &unstructured.Unstructured{Object: map[string]interface{}{
			"spec": map[string]interface{}{"insecureSkipVerify": true},
		}}
		st.SetGroupVersionKind(serversTransportGVK)
		st.SetNamespace(ns)
		st.SetName(cdiUploadProxy)
		st.SetLabels(map[string]string{managedByLabel: managedByOperator})
		h.log.Info("creating the ServersTransport of CDI's upload proxy", "serversTransport", ns+"/"+cdiUploadProxy)
		return h.client.Create(ctx, st)
	case err != nil:
		return err
	}
	if st.GetLabels()[managedByLabel] != managedByOperator {
		return nil
	}
	if skip, _, _ := unstructured.NestedBool(st.Object, "spec", "insecureSkipVerify"); skip {
		return nil
	}
	if err := unstructured.SetNestedField(st.Object, true, "spec", "insecureSkipVerify"); err != nil {
		return err
	}
	return h.client.Update(ctx, st)
}

// annotateUploadService names the ServersTransport on CDI's upload proxy
// Service, with a merge patch of that annotation only: cdi-operator owns the
// Service and keeps annotations it did not write. An annotation already
// naming another ServersTransport is the admin's, and stays.
func (h *CDIHook) annotateUploadService(ctx context.Context, svc *corev1.Service) error {
	ref := uploadTransportRef(svc.Namespace)
	current, ok := svc.Annotations[serversTransportAnnotation]
	switch {
	case current == ref:
		return nil
	case ok:
		h.log.V(1).Info("the upload proxy Service names another ServersTransport: kept",
			"service", svc.Namespace+"/"+svc.Name, "serversTransport", current)
		return nil
	}
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, serversTransportAnnotation, ref)
	if err := h.client.Patch(ctx, svc, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("annotate Service %s/%s: %w", svc.Namespace, svc.Name, err)
	}
	return nil
}

// ownUploadIngress tells whether ing is the Ingress the operator writes.
func ownUploadIngress(ing *networkingv1.Ingress) bool {
	return ing.Name == cdiUploadProxy && ing.Labels[managedByLabel] == managedByOperator
}

// legacyUploadIngress tells whether ing is, unchanged in what matters, the
// Ingress k4all 1.x applied for the upload proxy (cdi-ingress-routes.yaml,
// its hosts set by setup-feature-virt.sh), kept by clusters restored from
// 1.x: named cdi-uploadproxy, not the operator's, of class nginx with
// ssl-passthrough, and routing only to the proxy's Service. k4all wrote it,
// so on Traefik the operator takes it over, as the kubevirt-manager hook
// removes the Ingress 1.x wrote for it (#53): passed through, it hands the
// browser CDI's own certificate, renewed every day, on the host of 1.x's
// ingress IP. One the admin changed, its class included, is the admin's.
func legacyUploadIngress(ing *networkingv1.Ingress) bool {
	return ing.Name == cdiUploadProxy && ing.Labels[managedByLabel] != managedByOperator &&
		ing.Spec.IngressClassName != nil && *ing.Spec.IngressClassName == nginxClass &&
		sslPassthrough(ing) && uploadProxyHost(ing) != "" && otherIngressBackend(ing, cdiUploadProxy) == ""
}

// sslPassthrough tells whether ing asks NGINX to pass TLS through.
func sslPassthrough(ing *networkingv1.Ingress) bool {
	on, err := strconv.ParseBool(ing.Annotations[nginxAnnotationPrefix+"ssl-passthrough"])
	return err == nil && on
}

// writesUploadIngress tells whether the operator writes ing: its own, or
// 1.x's, which it takes over. It deletes only its own (removeUploadIngress).
func writesUploadIngress(ing *networkingv1.Ingress) bool {
	return ownUploadIngress(ing) || legacyUploadIngress(ing)
}

// uploadRouteTakenBy says why the operator must not publish the upload
// proxy, "" when it may: the CDIConfig names the proxy's address
// (uploadProxyURLOverride), or another Ingress in ns, the admin's, already
// gives CDI one.
func (h *CDIHook) uploadRouteTakenBy(ctx context.Context, ns string) (string, error) {
	cfg, found, err := getOperatorCR(ctx, h.client, cdiConfigGVK.GroupVersion().String(), cdiConfigGVK.Kind, cdiConfigKey)
	if err != nil {
		return "", err
	}
	if found {
		if override, _, _ := unstructured.NestedString(cfg.Object, "spec", "uploadProxyURLOverride"); override != "" {
			return "the CDIConfig sets uploadProxyURLOverride " + override, nil
		}
	}
	list := &networkingv1.IngressList{}
	if err := h.client.List(ctx, list, client.InNamespace(ns)); err != nil {
		return "", fmt.Errorf("list Ingresses in %s: %w", ns, err)
	}
	for i := range list.Items {
		ing := &list.Items[i]
		if writesUploadIngress(ing) || ing.DeletionTimestamp != nil {
			continue
		}
		if host := uploadProxyHost(ing); host != "" {
			return fmt.Sprintf("Ingress %s/%s publishes it on %s", ns, ing.Name, host), nil
		}
	}
	return "", nil
}

// uploadProxyHost is the host CDI takes from ing as the upload proxy's
// address, "" when it takes none: CDI's getURLFromIngress (v1.66.1), the
// first host of a default backend to the proxy's Service, else the host of
// the first rule with a path to it.
func uploadProxyHost(ing *networkingv1.Ingress) string {
	if b := ing.Spec.DefaultBackend; b != nil && b.Service != nil {
		if b.Service.Name != cdiUploadProxy || len(ing.Spec.Rules) == 0 {
			return ""
		}
		return ing.Spec.Rules[0].Host
	}
	for _, rule := range ing.Spec.Rules {
		if rule.HTTP == nil || rule.Host == "" {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			if path.Backend.Service != nil && path.Backend.Service.Name == cdiUploadProxy {
				return rule.Host
			}
		}
	}
	return ""
}

// ensureUploadIngress writes the Ingress cdi-uploadproxy in ns: host to the
// proxy's Service, of class className, on Traefik's HTTPS entry point only.
// The operator owns its class and its first rule, the one CDI takes the
// proxy's address from; rules after it on other hosts, labels, annotations
// and TLS entries others add (cert-manager's, for a certificate of the
// admin's) are kept. 1.x's Ingress is taken over: labelled as the
// operator's, its NGINX annotations and its rules on <ip>.nip.io hosts
// dropped, its other rules (the node's FQDN) kept after the operator's.
// Another Ingress of that name is left alone.
func (h *CDIHook) ensureUploadIngress(ctx context.Context, ns, host, className string) error {
	pathType := networkingv1.PathTypePrefix
	own := []networkingv1.IngressRule{{
		Host: host,
		IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
			Paths: []networkingv1.HTTPIngressPath{{
				Path:     "/",
				PathType: &pathType,
				Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
					Name: cdiUploadProxy,
					Port: networkingv1.ServiceBackendPort{Number: cdiUploadProxyPort},
				}},
			}},
		}},
	}}
	annotations := map[string]string{
		routerEntryPointsAnnotation: traefikHTTPSEntryPoint,
		routerTLSAnnotation:         "true",
	}

	ing := &networkingv1.Ingress{}
	err := h.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: cdiUploadProxy}, ing)
	if apierrors.IsNotFound(err) {
		ing = &networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{
				Name:        cdiUploadProxy,
				Namespace:   ns,
				Labels:      map[string]string{managedByLabel: managedByOperator},
				Annotations: annotations,
			},
			Spec: networkingv1.IngressSpec{IngressClassName: &className, Rules: own},
		}
		h.log.Info("publishing CDI's upload proxy", "ingress", ns+"/"+cdiUploadProxy, "host", host, "class", className)
		return h.client.Create(ctx, ing)
	}
	if err != nil {
		return fmt.Errorf("get Ingress %s/%s: %w", ns, cdiUploadProxy, err)
	}
	if !writesUploadIngress(ing) {
		return nil
	}
	changed := false
	var others []networkingv1.IngressRule
	if legacyUploadIngress(ing) {
		h.log.Info("taking over the Ingress k4all 1.x wrote for CDI's upload proxy", "ingress", ns+"/"+cdiUploadProxy,
			"hosts", ingressHosts(ing))
		if ing.Labels == nil {
			ing.Labels = map[string]string{}
		}
		ing.Labels[managedByLabel] = managedByOperator
		for key := range ing.Annotations {
			if strings.HasPrefix(key, nginxAnnotationPrefix) || key == lastAppliedAnnotation {
				delete(ing.Annotations, key)
			}
		}
		for _, rule := range ing.Spec.Rules {
			if !strings.HasSuffix(rule.Host, nipSuffix) {
				others = append(others, rule)
			}
		}
		changed = true
	} else if len(ing.Spec.Rules) > 1 {
		others = ing.Spec.Rules[1:]
	}
	rules := own
	for _, rule := range others {
		if rule.Host != host {
			rules = append(rules, rule)
		}
	}
	changed = changed || ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != className ||
		ing.Spec.DefaultBackend != nil || !equality.Semantic.DeepEqual(ing.Spec.Rules, rules)
	for k, v := range annotations {
		changed = changed || ing.Annotations[k] != v
	}
	if !changed {
		return nil
	}
	if ing.Annotations == nil {
		ing.Annotations = map[string]string{}
	}
	maps.Copy(ing.Annotations, annotations)
	ing.Spec.IngressClassName = &className
	ing.Spec.DefaultBackend = nil
	ing.Spec.Rules = rules
	h.log.Info("publishing CDI's upload proxy", "ingress", ns+"/"+cdiUploadProxy, "host", host, "class", className)
	return h.client.Update(ctx, ing)
}

// removeUploadIngress deletes the Ingress the operator wrote for the upload
// proxy, because of why: the admin's choice (uploadRouteTakenBy), or CDI
// uninstalled. Only its own: 1.x's, not taken over yet, may be the route the
// admin's uploadProxyURLOverride names, and goes with CDI's namespace.
func (h *CDIHook) removeUploadIngress(ctx context.Context, ns, why string) error {
	ing := &networkingv1.Ingress{}
	err := h.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: cdiUploadProxy}, ing)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get Ingress %s/%s: %w", ns, cdiUploadProxy, err)
	}
	if !ownUploadIngress(ing) {
		return nil
	}
	h.log.Info("removing k4all's Ingress of CDI's upload proxy", "ingress", ns+"/"+cdiUploadProxy, "why", why)
	if err := h.client.Delete(ctx, ing, client.Preconditions{UID: &ing.UID}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete Ingress %s/%s: %w", ns, cdiUploadProxy, err)
	}
	return nil
}

// removeUploadRoute deletes what syncUploadRoute wrote in ns, when CDI is
// uninstalled: its Ingress and its ServersTransport. CDI's namespace usually
// goes with CDI, and them with it; the Service goes with CDI too, so its
// annotation is not touched.
func (h *CDIHook) removeUploadRoute(ctx context.Context, ns string) error {
	if err := h.removeUploadIngress(ctx, ns, "CDI is uninstalled"); err != nil {
		return err
	}
	st := &unstructured.Unstructured{}
	st.SetGroupVersionKind(serversTransportGVK)
	err := h.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: cdiUploadProxy}, st)
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return nil
	case err != nil:
		return fmt.Errorf("get ServersTransport %s/%s: %w", ns, cdiUploadProxy, err)
	}
	if st.GetLabels()[managedByLabel] != managedByOperator {
		return nil
	}
	if err := h.client.Delete(ctx, st); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete ServersTransport %s/%s: %w", ns, cdiUploadProxy, err)
	}
	return nil
}

// lastAppliedAnnotation is where kubectl apply keeps what it applied: on
// 1.x's Ingress, 1.x's manifest, which the operator's version no longer is.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// nipSuffix ends the hosts of an ingress domain (nipDomain), today's or an
// older ingress IP's.
const nipSuffix = ".nip.io"

// ingressHosts are the hosts of ing's rules.
func ingressHosts(ing *networkingv1.Ingress) []string {
	hosts := make([]string, 0, len(ing.Spec.Rules))
	for _, rule := range ing.Spec.Rules {
		hosts = append(hosts, rule.Host)
	}
	return hosts
}
