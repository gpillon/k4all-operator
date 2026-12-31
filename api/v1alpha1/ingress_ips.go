package v1alpha1

// DedicatedIPs returns the LoadBalancer IPs the ingress controllers ask for,
// each once: Traefik's, then Cilium's.
func (in *IngressConfig) DedicatedIPs() []string {
	var ips []string
	if in.Traefik != nil && in.Traefik.DedicatedIP != "" {
		ips = append(ips, in.Traefik.DedicatedIP)
	}
	if ip := in.Cilium.DedicatedIP; ip != "" && (len(ips) == 0 || ips[0] != ip) {
		ips = append(ips, ip)
	}
	return ips
}
