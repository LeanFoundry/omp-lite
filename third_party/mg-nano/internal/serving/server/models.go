package server

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/authz"
	"github.com/LeanFoundry/mg-nano/internal/serving/metrics"
)

// models answers GET /v1/models and GET /models: the model groups the key
// may request, in the OpenAI list shape. It authenticates like an inference
// request but touches no budget or rate limit.
func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	sw := &statusWriter{ResponseWriter: w}
	c := &Call{H: h, R: r, ID: newUUID(), Start: time.Now(), w: sw, sw: sw}
	metrics.InFlight(1)
	defer func() {
		metrics.InFlight(-1)
		c.observe(time.Now())
		c.logAccess(sw.status)
	}()

	v, fresh := h.Store.Admitting(time.Now())
	if v == nil || !fresh || h.Authz == nil {
		c.fail(Unavailable("no fresh settings version"))
		return
	}
	c.V = v
	h.Observe(v)
	areq := authz.Request{Route: r.URL.Path, Method: r.Method, Headers: r.Header, PeerIP: peerIP(r)}
	c.clientIP = h.Authz.ClientIP(v, areq)
	auth, err := h.Authz.Authenticate(r.Context(), v, areq)
	if err != nil {
		c.denied(err)
		return
	}
	c.Principal, c.authed = auth.Principal, true

	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	names := auth.VisibleModels()
	data := make([]model, 0, len(names))
	for _, name := range names {
		data = append(data, model{name, "model", 0, "modelgateway"})
	}
	body, err := json.Marshal(struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{"list", data})
	if err != nil {
		c.fail(internalError())
		return
	}
	c.committed = true
	c.setHeaders(w.Header())
	writeBody(sw, http.StatusOK, body)
}
