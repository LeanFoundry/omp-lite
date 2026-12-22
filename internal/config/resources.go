package config

import (
	"strings"
)

// GuideURL is the user guide; setup messages add the anchor of a section of
// docs/index.html.
const GuideURL = "https://leanfoundry.github.io/omp-lite/guide.html"

const (
	envNativeGateway   = "OMP_NATIVE_GATEWAY"
	envNativeGatewayPI = "PI_NATIVE_GATEWAY"
	envSearchRoutes    = "OMP_SEARCH_ROUTES"
	envSearchRoutesPI  = "PI_SEARCH_ROUTES"
)

func searchRoutesFor(env map[string]string) []string {
	v := envFirst(env, envSearchRoutes, envSearchRoutesPI)
	if v == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
