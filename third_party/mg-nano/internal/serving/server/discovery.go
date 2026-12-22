package server

import (
	"encoding/json"
	"net/http"
	"sort"
)

type discoveryRoute struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// rootHandler answers GET / with the paths an LLM client can call. Operational
// paths (health, readiness, metrics) and the root itself are left out: they are
// not for end users and some are blocked at the public edge.
func rootHandler(h *Handler) http.HandlerFunc {
	routes := []discoveryRoute{}
	if h != nil {
		routes = append(routes, discoveryRoute{"GET", "/v1/models"}, discoveryRoute{"GET", "/models"})
		for _, api := range h.APIs {
			for _, path := range api.Routes() {
				routes = append(routes, discoveryRoute{"POST", path})
			}
		}
	}
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Path == routes[j].Path {
			return routes[i].Method < routes[j].Method
		}
		return routes[i].Path < routes[j].Path
	})
	body, _ := json.Marshal(struct {
		Routes []discoveryRoute `json:"routes"`
	}{routes})
	return func(w http.ResponseWriter, _ *http.Request) { writeBody(w, http.StatusOK, body) }
}
