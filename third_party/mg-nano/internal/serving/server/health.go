// Package server owns the gateway's HTTP surface.
package server

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/metrics"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
	"github.com/LeanFoundry/mg-nano/internal/shared/buildinfo"
)

// NewMux returns the gateway's HTTP routes.
//
// GET /healthz reports process liveness. GET /readyz reports whether a
// settings version is published and fresh and whether the pending queue has
// room (it is full from the refusal at SERVING_ACCOUNTING_MAX_PENDING or
// _MAX_BYTES until it drains below 90% of its limits); when either is not so,
// the gateway cannot admit traffic and answers 503. GET /metrics serves the process metrics.
// When h is non-nil, every route of each of h.APIs is served for POST and
// GET /v1/models and /models list the models a key may request; h.MetricsExtra
// adds its output to /metrics. Every response carries the security headers.
func NewMux(store *settings.Store, h *Handler) http.Handler {
	full := func() bool { return false }
	if h != nil && h.Writer != nil {
		full = h.Writer.QueueFull
	}
	return newMux(store, h, full)
}

// newMux is NewMux with the queue-full state it reports on /readyz.
func newMux(store *settings.Store, h *Handler, full func() bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", rootHandler(h))
	getenv := os.Getenv
	if h != nil && h.Env != nil {
		getenv = func(name string) string { value, _ := h.Env(name); return value }
	}
	if debug := newDebugEndpoint(getenv("SERVING_DEBUG_ENDPOINT_ENABLED"), buildinfo.Component()); debug != nil {
		mux.Handle("GET /debug/version/previous", debug)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		v, fresh := store.Admitting(time.Now())
		switch {
		case v == nil:
			http.Error(w, "no settings version published", http.StatusServiceUnavailable)
			return
		case !fresh:
			http.Error(w, "settings version expired", http.StatusServiceUnavailable)
			return
		}
		if full() {
			http.Error(w, "accounting queue full", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			Generation uint64    `json:"generation"`
			LoadedAt   time.Time `json:"loaded_at"`
			VerifiedAt time.Time `json:"verified_at"`
		}{v.Generation, v.LoadedAt, store.VerifiedAt()})
	})
	var extra func(io.Writer)
	if h != nil {
		extra = h.MetricsExtra
		mux.HandleFunc("GET /v1/models", h.models)
		mux.HandleFunc("GET /models", h.models)
		for _, api := range h.APIs {
			for _, route := range api.Routes() {
				mux.Handle("POST "+route, apiHandler{h: h, api: api})
			}
		}
	}
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		metrics.ServeStream(w, r, func(out io.Writer) error {
			if err := metrics.WriteText(out); err != nil {
				return err
			}
			if extra != nil {
				extra(out)
			}
			return nil
		})
	})
	return withSecurityHeaders(mux)
}
