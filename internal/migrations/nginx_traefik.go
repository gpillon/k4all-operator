package migrations

import k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"

// nginxToTraefik moved ingress.nginx to ingress.traefik when Traefik took
// ingress-nginx's place (k4all v2.4.0). The CRD has no ingress.nginx from
// operator v0.10.0 on: the API server drops the key before the operator can
// read it, so nothing is left to move. The entry keeps its place in All, and
// its Due, which holds back the migrations after it until Traefik is the
// release's ingress controller: a new ClusterConfig, or one restored without
// its annotations, counts it as before.
var nginxToTraefik = Migration{
	Name: "nginx-to-traefik",
	Due: func(rm *k4allv1alpha1.ReleaseManifest) bool {
		traefik, ok := rm.Spec.Components["traefik"]
		if !ok || traefik.Management == k4allv1alpha1.ComponentManagementRemoved {
			return false
		}
		nginx, ok := rm.Spec.Components[hooksIngressNginx]
		return !ok || nginx.Management == k4allv1alpha1.ComponentManagementRemoved
	},
}
