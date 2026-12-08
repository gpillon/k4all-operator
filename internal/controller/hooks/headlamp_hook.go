package hooks

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// headlampDefaultNamespace is used when the component spec does not set a namespace.
	headlampDefaultNamespace = "headlamp"
	// headlampReleaseName is the name of the Helm-managed ServiceAccount, Service and Ingress.
	headlampReleaseName = "headlamp"
	// headlampAdminName is the name of the operator-managed admin
	// ServiceAccount, whose token is the dashboard's login.
	headlampAdminName = "headlamp-admin"
	// headlampAdminBinding is the operator's ClusterRoleBinding that gives
	// that ServiceAccount cluster-admin. Not headlamp-admin: the chart
	// writes its own binding under that name ("<fullname>-admin", for the
	// pod's ServiceAccount), and each Helm upgrade put the chart's subject
	// back in the binding the operator shared with it (#64).
	headlampAdminBinding = "k4all-headlamp-admin"
	// managedByLabel marks what the operator writes.
	managedByLabel    = "app.kubernetes.io/managed-by"
	managedByOperator = "k4all-operator"
)

// HeadlampHook configures the Headlamp dashboard:
//   - Gives it the plugins of the release whose feature is on or held,
//     merged with those of componentOverrides.headlamp (MergeOverride,
//     headlamp_plugins.go)
//   - Creates admin ServiceAccount + ClusterRoleBinding (the binding before
//     the Helm step too, PreInstall)
//   - Creates long-lived token Secret
//   - Publishes the dashboard on dashboard.<ingress IP>.nip.io, through
//     Traefik from k4all v2.6.0 and NGINX before (ensureIngress)
type HeadlampHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
}

func NewHeadlampHook(c client.Client, log logr.Logger) *HeadlampHook {
	return &HeadlampHook{client: c, log: log}
}

// headlampNamespace is where Headlamp runs.
func headlampNamespace(spec k4allv1alpha1.ComponentSpec) string {
	if spec.Namespace != "" {
		return spec.Namespace
	}
	return headlampDefaultNamespace
}

// PreInstall gives the login token's ServiceAccount its rights before the
// Helm step, which PostInstall does again after it: a Helm step that fails,
// or stops half way, leaves them in place (#64). On a new cluster the
// binding names a ServiceAccount PostInstall creates.
func (h *HeadlampHook) PreInstall(ctx context.Context, _ string, spec k4allv1alpha1.ComponentSpec,
	_ k4allv1alpha1.ClusterConfigSpec, values map[string]interface{}) (map[string]interface{}, error) {
	if err := h.ensureClusterRoleBinding(ctx, headlampNamespace(spec)); err != nil {
		return nil, fmt.Errorf("headlamp cluster role binding: %w", err)
	}
	return values, nil
}

func (h *HeadlampHook) PostInstall(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) error {
	ns := headlampNamespace(spec)

	if err := h.ensureAdminSA(ctx, ns); err != nil {
		return fmt.Errorf("headlamp admin SA: %w", err)
	}

	if err := h.ensureClusterRoleBinding(ctx, ns); err != nil {
		return fmt.Errorf("headlamp cluster role binding: %w", err)
	}

	if err := h.ensurePodClusterRoleBinding(ctx, ns); err != nil {
		return fmt.Errorf("headlamp pod cluster role binding: %w", err)
	}

	if err := h.ensureTokenSecret(ctx, ns); err != nil {
		return fmt.Errorf("headlamp token secret: %w", err)
	}

	if err := h.ensureIngress(ctx, ns, config); err != nil {
		return fmt.Errorf("headlamp ingress: %w", err)
	}

	h.log.Info("headlamp post-install complete", "namespace", ns)
	return nil
}

func (h *HeadlampHook) ensureAdminSA(ctx context.Context, namespace string) error {
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      headlampAdminName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "k4all-operator",
			},
		},
	}

	existing := &corev1.ServiceAccount{}
	if err := h.client.Get(ctx, types.NamespacedName{Name: sa.Name, Namespace: sa.Namespace}, existing); err != nil {
		if errors.IsNotFound(err) {
			return h.client.Create(ctx, sa)
		}
		return err
	}
	return nil
}

// ensureClusterRoleBinding gives the login token's ServiceAccount
// cluster-admin through the operator's own binding, k4all-headlamp-admin:
// created when missing, its roleRef and subject put back when they changed.
// The binding headlamp-admin is the chart's, and left to it: operators up to
// v0.6.1 wrote the login's binding under that name.
func (h *HeadlampHook) ensureClusterRoleBinding(ctx context.Context, namespace string) error {
	desired := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:   headlampAdminBinding,
			Labels: map[string]string{managedByLabel: managedByOperator},
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     "cluster-admin",
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      headlampAdminName,
				Namespace: namespace,
			},
		},
	}

	existing := &rbacv1.ClusterRoleBinding{}
	if err := h.client.Get(ctx, types.NamespacedName{Name: desired.Name}, existing); err != nil {
		if errors.IsNotFound(err) {
			h.log.Info("creating the ClusterRoleBinding of the dashboard login", "clusterRoleBinding", desired.Name)
			return h.client.Create(ctx, desired)
		}
		return err
	}

	if existing.RoleRef != desired.RoleRef {
		// roleRef cannot change: the binding is made again.
		h.log.Info("ClusterRoleBinding of the dashboard login points at another role: made again",
			"clusterRoleBinding", desired.Name, "roleRef", existing.RoleRef.Kind+"/"+existing.RoleRef.Name)
		if err := h.client.Delete(ctx, existing, client.Preconditions{UID: &existing.UID}); err != nil && !errors.IsNotFound(err) {
			return err
		}
		return h.client.Create(ctx, desired)
	}

	if !equality.Semantic.DeepEqual(existing.Subjects, desired.Subjects) ||
		existing.Labels[managedByLabel] != managedByOperator {
		existing.Subjects = desired.Subjects
		if existing.Labels == nil {
			existing.Labels = map[string]string{}
		}
		existing.Labels[managedByLabel] = managedByOperator
		return h.client.Update(ctx, existing)
	}
	return nil
}

// ensurePodClusterRoleBinding grants cluster-admin to the Helm-managed "headlamp"
// ServiceAccount used by the pod, so in-cluster mode has full visibility.
func (h *HeadlampHook) ensurePodClusterRoleBinding(ctx context.Context, namespace string) error {
	desired := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: "headlamp-pod-admin",
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "k4all-operator",
			},
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     "cluster-admin",
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      headlampReleaseName,
				Namespace: namespace,
			},
		},
	}

	existing := &rbacv1.ClusterRoleBinding{}
	if err := h.client.Get(ctx, types.NamespacedName{Name: desired.Name}, existing); err != nil {
		if errors.IsNotFound(err) {
			return h.client.Create(ctx, desired)
		}
		return err
	}
	return nil
}

func (h *HeadlampHook) ensureTokenSecret(ctx context.Context, namespace string) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "headlamp-admin-token",
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "k4all-operator",
			},
			Annotations: map[string]string{
				"kubernetes.io/service-account.name": headlampAdminName,
			},
		},
		Type: corev1.SecretTypeServiceAccountToken,
	}

	existing := &corev1.Secret{}
	if err := h.client.Get(ctx, types.NamespacedName{Name: secret.Name, Namespace: secret.Namespace}, existing); err != nil {
		if errors.IsNotFound(err) {
			return h.client.Create(ctx, secret)
		}
		return err
	}
	return nil
}

const headlampDefaultPort = 4466

// DashboardHostAnnotation on the dashboard Ingress names the rule the hook
// manages; update-routes.sh on the host adds others to the same Ingress.
const DashboardHostAnnotation = "k4all.magesgate.com/dashboard-host"

// Settings of the dashboard Ingress on Traefik (k4all v2.6.0 and later).
const (
	traefikMiddlewaresAnnotation = "traefik.ingress.kubernetes.io/router.middlewares"
	// dashboardRedirect is the Middleware traefik/redirect-https that the
	// k4all Traefik values create: HTTP to HTTPS, permanent.
	dashboardRedirect     = "traefik-redirect-https@kubernetescrd"
	nginxAnnotationPrefix = "nginx.ingress.kubernetes.io/"
)

var middlewareGVK = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}

// ensureIngress publishes the dashboard on dashboard.<ingress IP>.nip.io,
// the controller's dedicated IP or else the node's: through Traefik once the
// cluster has Traefik's IngressClass (traefikClass), through NGINX before.
// Without that IngressClass an existing Ingress keeps the class it has, and
// a new one gets nginx.
// It manages that rule, the class and its own annotations, and drops the
// nip.io rules of the workers' addresses (withDashboardRule); other rules,
// the tls entries and other annotations on the Ingress are left as they are.
func (h *HeadlampHook) ensureIngress(ctx context.Context, namespace string, config k4allv1alpha1.ClusterConfigSpec) error {
	traefikIngressClass, err := h.traefikClass(ctx)
	if err != nil {
		return err
	}
	onTraefik := traefikIngressClass != ""
	// The controller's dedicated IP, when it has one, is where it listens;
	// else the node's own ports, on the node nodeInternalIP chooses.
	ip := dashboardDedicatedIP(config, onTraefik)
	var elsewhere []string
	if ip == "" {
		nodes, err := readIngressNodes(ctx, h.client)
		if err != nil {
			h.log.Error(err, "cannot detect cluster IP for headlamp ingress, skipping")
			return nil
		}
		ip, elsewhere = nodes.ip, nodes.elsewhere
	}
	redirect := false
	if onTraefik {
		if redirect, err = h.redirectMiddlewareExists(ctx); err != nil {
			return err
		}
	}
	host := fmt.Sprintf("dashboard.%s.nip.io", ip)

	ing := &networkingv1.Ingress{}
	err = h.client.Get(ctx, types.NamespacedName{Name: headlampReleaseName, Namespace: namespace}, ing)
	create := errors.IsNotFound(err)
	if err != nil && !create {
		return err
	}
	if create {
		ing = &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{
			Name:      headlampReleaseName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by":  "k4all-operator",
				"k4all.magesgate.com/dashboard": "true",
			},
		}}
	}
	if ing.Annotations == nil {
		ing.Annotations = map[string]string{}
	}

	className := nginxClass
	if !create && ing.Spec.IngressClassName != nil && *ing.Spec.IngressClassName != "" {
		className = *ing.Spec.IngressClassName
	}
	if onTraefik {
		className = traefikIngressClass
		for key := range ing.Annotations {
			if strings.HasPrefix(key, nginxAnnotationPrefix) {
				delete(ing.Annotations, key)
			}
		}
		if redirect {
			ing.Annotations[traefikMiddlewaresAnnotation] = dashboardRedirect
		} else if ing.Annotations[traefikMiddlewaresAnnotation] == dashboardRedirect {
			delete(ing.Annotations, traefikMiddlewaresAnnotation)
		}
	} else if className == nginxClass {
		ing.Annotations[nginxAnnotationPrefix+"backend-protocol"] = "HTTP"
	} else {
		h.log.Info("no IngressClass of Traefik's controller: the dashboard Ingress keeps its class",
			"ingress", namespace+"/"+headlampReleaseName, "class", className)
	}
	ing.Spec.IngressClassName = &className
	ing.Spec.Rules = withDashboardRule(ing.Spec.Rules, ing.Annotations[DashboardHostAnnotation], host, nipHosts(elsewhere))
	ing.Annotations[DashboardHostAnnotation] = host

	if create {
		h.log.Info("creating headlamp ingress", "host", host, "class", className)
		return h.client.Create(ctx, ing)
	}
	return h.client.Update(ctx, ing)
}

// dashboardDedicatedIP is the ingress controller's dedicated IP, where the
// dashboard is published when it has one: Traefik's once the cluster has
// Traefik's IngressClass (onTraefik), NGINX's before. "" without one.
func dashboardDedicatedIP(config k4allv1alpha1.ClusterConfigSpec, onTraefik bool) string {
	if onTraefik {
		return traefikConfig(config.Ingress).DedicatedIP
	}
	return config.Ingress.NginxSettings().DedicatedIP
}

// ClusterInputs implements ClusterInputs: without a dedicated IP, the
// dashboard's host is dashboard.<address>.nip.io of the node chosen
// (nodeInternalIP), so Headlamp is applied again, and its Ingress moved
// (PostInstall), when that address changes. A cluster where operator v0.7.0
// published a worker's address gets the control plane's at the upgrade
// (#103).
func (h *HeadlampHook) ClusterInputs(ctx context.Context, _ k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec) (string, error) {
	class, err := h.traefikClass(ctx)
	if err != nil {
		return "", err
	}
	if dashboardDedicatedIP(config, class != "") != "" {
		return "", nil
	}
	return ingressNodeInputs(ctx, h.client)
}

// nipHosts are the dashboard's nip.io hosts of ips.
func nipHosts(ips []string) []string {
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, fmt.Sprintf("dashboard.%s.nip.io", ip))
	}
	return out
}

// withDashboardRule puts the dashboard rule for host in place of the one the
// hook wrote before (owned), or of one already for host, or else after the
// other rules. Rules whose host is in dead go: the nip.io hosts of the
// nodes the ingress controller does not run on (the workers), where nothing
// answers, that operator v0.7.0 and earlier, which took the first node the
// cache listed, may have left (#103).
func withDashboardRule(rules []networkingv1.IngressRule, owned, host string, dead []string) []networkingv1.IngressRule {
	pathType := networkingv1.PathTypePrefix
	rule := networkingv1.IngressRule{
		Host: host,
		IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
			Paths: []networkingv1.HTTPIngressPath{{
				Path:     "/",
				PathType: &pathType,
				Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
					Name: headlampReleaseName,
					Port: networkingv1.ServiceBackendPort{Number: headlampDefaultPort},
				}},
			}},
		}},
	}
	out := make([]networkingv1.IngressRule, 0, len(rules)+1)
	placed := false
	for _, r := range rules {
		if r.Host != host && (owned == "" || r.Host != owned) {
			if !slices.Contains(dead, r.Host) {
				out = append(out, r)
			}
			continue
		}
		if !placed {
			out = append(out, rule)
			placed = true
		}
	}
	if !placed {
		out = append(out, rule)
	}
	return out
}

const (
	// traefikController is the controller of Traefik's IngressClass.
	traefikController = "traefik.io/ingress-controller"
	// traefikClassName is the IngressClass the k4all Traefik chart creates.
	traefikClassName = "traefik"
	// nginxClass is the class of the dashboard before Traefik.
	nginxClass = "nginx"
)

// traefikClass is the IngressClass Traefik serves: one whose controller is
// Traefik's, traefik first, else the first by name; "" when the cluster has
// none. It decides from the cluster, not from the ReleaseManifest: a cluster
// restored from 1.x lists Traefik in its release while the 1.x controller
// still serves, and has no such IngressClass. An Ingress of class traefik
// would be served by nobody there (#65).
func (h *HeadlampHook) traefikClass(ctx context.Context) (string, error) {
	classes := &networkingv1.IngressClassList{}
	if err := h.client.List(ctx, classes); err != nil {
		return "", fmt.Errorf("list IngressClasses: %w", err)
	}
	var names []string
	for _, c := range classes.Items {
		if c.Spec.Controller == traefikController && c.DeletionTimestamp == nil {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return "", nil
	}
	if slices.Contains(names, traefikClassName) {
		return traefikClassName, nil
	}
	sort.Strings(names)
	return names[0], nil
}

// redirectMiddlewareExists: Traefik drops a router whose middleware is
// missing, so the dashboard only uses the redirect when it is there.
func (h *HeadlampHook) redirectMiddlewareExists(ctx context.Context) (bool, error) {
	m := &unstructured.Unstructured{}
	m.SetGroupVersionKind(middlewareGVK)
	err := h.client.Get(ctx, types.NamespacedName{Namespace: "traefik", Name: "redirect-https"}, m)
	switch {
	case err == nil:
		return true, nil
	case errors.IsNotFound(err) || meta.IsNoMatchError(err):
		h.log.Info("no Middleware traefik/redirect-https: the dashboard has no HTTPS redirect")
		return false, nil
	}
	return false, fmt.Errorf("read Middleware traefik/redirect-https: %w", err)
}

// Cleanup deletes what the hook wrote, best effort, after Helm uninstalled
// the chart. Of the binding headlamp-admin, only one an operator up to
// v0.6.1 created (its label says so): the chart's went with the chart.
func (h *HeadlampHook) Cleanup(ctx context.Context, _ string, _ k4allv1alpha1.ClusterConfigSpec) error {
	ns := headlampDefaultNamespace
	h.log.Info("cleaning up headlamp resources", "namespace", ns)

	secret := &corev1.Secret{}
	secret.Name = "headlamp-admin-token"
	secret.Namespace = ns
	if err := h.client.Delete(ctx, secret); err != nil && !errors.IsNotFound(err) {
		h.log.V(1).Info("headlamp secret delete (best-effort)", "error", err)
	}

	sa := &corev1.ServiceAccount{}
	sa.Name = headlampAdminName
	sa.Namespace = ns
	if err := h.client.Delete(ctx, sa); err != nil && !errors.IsNotFound(err) {
		h.log.V(1).Info("headlamp SA delete (best-effort)", "error", err)
	}

	crb := &rbacv1.ClusterRoleBinding{}
	crb.Name = headlampAdminBinding
	if err := h.client.Delete(ctx, crb); err != nil && !errors.IsNotFound(err) {
		h.log.V(1).Info("headlamp CRB delete (best-effort)", "error", err)
	}
	h.deleteLegacyAdminBinding(ctx)

	podCrb := &rbacv1.ClusterRoleBinding{}
	podCrb.Name = "headlamp-pod-admin"
	if err := h.client.Delete(ctx, podCrb); err != nil && !errors.IsNotFound(err) {
		h.log.V(1).Info("headlamp pod CRB delete (best-effort)", "error", err)
	}

	ingress := &networkingv1.Ingress{}
	ingress.Name = headlampReleaseName
	ingress.Namespace = ns
	if err := h.client.Delete(ctx, ingress); err != nil && !errors.IsNotFound(err) {
		h.log.V(1).Info("headlamp ingress delete (best-effort)", "error", err)
	}

	h.log.Info("headlamp cleanup complete")
	return nil
}

// deleteLegacyAdminBinding deletes the ClusterRoleBinding headlamp-admin
// when an operator up to v0.6.1 created it (labelled managed-by
// k4all-operator), best effort: with the ServiceAccount gone it would give
// cluster-admin to whoever makes a ServiceAccount of that name again. The
// chart's own binding of that name is the chart's.
func (h *HeadlampHook) deleteLegacyAdminBinding(ctx context.Context) {
	legacy := &rbacv1.ClusterRoleBinding{}
	if err := h.client.Get(ctx, types.NamespacedName{Name: headlampAdminName}, legacy); err != nil {
		if !errors.IsNotFound(err) {
			h.log.V(1).Info("headlamp legacy CRB read (best-effort)", "error", err)
		}
		return
	}
	if legacy.Labels[managedByLabel] != managedByOperator {
		return
	}
	if err := h.client.Delete(ctx, legacy, client.Preconditions{UID: &legacy.UID}); err != nil && !errors.IsNotFound(err) {
		h.log.V(1).Info("headlamp legacy CRB delete (best-effort)", "error", err)
	}
}
