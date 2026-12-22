package server

import "net/http"

// NewAPIHandler serves each route of h.APIs for POST and GET /v1/models and
// /models, like NewMux, but without the health, metrics and debug routes and
// without http.ServeMux, so an in-process caller links only the request path.
// Every other path is 404; a known path with another method is 405.
func NewAPIHandler(h *Handler) http.Handler {
	routes := map[string]http.Handler{}
	for _, api := range h.APIs {
		for _, route := range api.Routes() {
			routes[route] = apiHandler{h: h, api: api}
		}
	}
	return withSecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if api, ok := routes[p]; ok {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
				return
			}
			api.ServeHTTP(w, r)
			return
		}
		if p == "/v1/models" || p == "/models" {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
				return
			}
			h.models(w, r)
			return
		}
		http.NotFound(w, r)
	}))
}
