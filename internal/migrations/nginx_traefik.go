package migrations

import (
	"context"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// traefikReplacesNginx: Traefik is the release's ingress controller, and
// ingress-nginx is not.
func traefikReplacesNginx(rm *k4allv1alpha1.ReleaseManifest) bool {
	traefik, ok := rm.Spec.Components["traefik"]
	if !ok || traefik.Management == k4allv1alpha1.ComponentManagementRemoved {
		return false
	}
	nginx, ok := rm.Spec.Components[hooksIngressNginx]
	return !ok || nginx.Management == k4allv1alpha1.ComponentManagementRemoved
}

// nginxToTraefik moved ingress.nginx to ingress.traefik, from k4all v2.4.0
// on. The CRD has no ingress.nginx from operator v0.8.0, so nothing is left to
// move: the entry keeps its place in All.
var nginxToTraefik = Migration{
	Name: "nginx-to-traefik",
	Due:  traefikReplacesNginx,
}

// traefikSettings: up to operator v0.7 a ClusterConfig with no
// ingress.traefik gave Traefik the settings of ingress.nginx. nginxToTraefik
// moved them once; an ingress.nginx written after that (an old file applied
// again) stayed, and still counted. The API server drops it with the CRD of
// v0.8.0, before the operator can read it, and Traefik would lose its IP. The
// settings are read back from the Traefik that runs instead.
var traefikSettings = Migration{
	Name: "traefik-settings",
	Due:  traefikReplacesNginx,
	Read: func(ctx context.Context, env Env, spec *k4allv1alpha1.ClusterConfigSpec) error {
		if spec.Ingress.Traefik != nil {
			return nil
		}
		running, err := hooks.RunningTraefikSettings(ctx, env.Client)
		if err != nil {
			return err
		}
		spec.Ingress.Traefik = running
		return nil
	},
}
