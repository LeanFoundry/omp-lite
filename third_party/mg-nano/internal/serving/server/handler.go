package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/accounting"
	"github.com/LeanFoundry/mg-nano/internal/serving/authz"
	"github.com/LeanFoundry/mg-nano/internal/serving/limits"
	"github.com/LeanFoundry/mg-nano/internal/serving/metrics"
	"github.com/LeanFoundry/mg-nano/internal/serving/router"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// Handler serves the inbound APIs, each on the routes of its API.
//
// Before serving owns a request it checks, in order:
//
//  1. entry limits: body size and encoding, request byte budget, a free
//     stream permit (503 with Retry-After when full);
//  2. a fresh settings version, kept for the whole request (503);
//  3. the body, read by the API's parser (by default a JSON object with a
//     model), and the request headers;
//  4. the API's own body validation (API.Begin);
//  5. accounting capacity (503).
//
// None of these writes to Valkey. After that the request is serving's:
// authentication, model access and routing, the deployment checks, the
// budgets and rate limits, the provider attempts with retries and fallbacks,
// the response and the accounting outcome.
type Handler struct {
	Store  *settings.Store
	Authz  *authz.Checker
	Router *router.Router
	Client *http.Client
	Writer *accounting.Writer
	Limits limits.Config
	// Permits and Budget are shared by every API.
	Permits *limits.Permits
	Budget  *limits.Budget
	// APIs are the inbound APIs NewMux serves.
	APIs []API
	// Families maps an (API, family name) pair to its adapter. A deployment
	// whose family is missing here cannot serve that API.
	Families map[FamilyKey]Family
	// Env reads the environment, config's environment section first.
	Env func(string) (string, bool)
	Log *slog.Logger
	// WriteTimeout bounds every write to the client. A client that has not
	// accepted the bytes by then is treated as gone.
	WriteTimeout time.Duration
	// Version is the build version sent as x-mg-version.
	Version string
	// MetricsExtra, when set, appends the gateway health metrics (package
	// gwmetrics) to every /metrics response.
	MetricsExtra func(io.Writer)

	// observed is the version whose metrics catalog was last installed;
	// observeMu makes the installation of one version complete before any
	// request that saw it proceeds.
	observed  atomic.Pointer[settings.Version]
	observeMu sync.Mutex
}

// Observe installs what depends on the settings version: the metrics catalog.
// It does nothing for a version it has seen, so the request path and startup
// can both call it.
func (h *Handler) Observe(v *settings.Version) {
	if v == nil || h.observed.Load() == v {
		return
	}
	h.observeMu.Lock()
	defer h.observeMu.Unlock()
	cur := h.observed.Load()
	if cur == v {
		return
	}
	// A request that read an older version before a newer one was installed
	// must not roll the catalog back to it.
	if cur != nil && v.Generation < cur.Generation {
		return
	}
	cat := metrics.Catalog{}
	seen := map[string]bool{}
	for _, d := range v.Deployments {
		cat.Deployments = append(cat.Deployments, d.ID)
		if !seen[d.Group] {
			seen[d.Group] = true
			cat.Groups = append(cat.Groups, d.Group)
		}
	}
	metrics.SetCatalog(cat)
	h.observed.Store(v)
}

// apiHandler serves one API's routes.
type apiHandler struct {
	h   *Handler
	api API
}

func (a apiHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := a.h
	sw := &statusWriter{ResponseWriter: w}
	c := &Call{H: h, API: a.api, R: r, ID: newUUID(), Start: time.Now(), w: sw, sw: sw}
	metrics.InFlight(1)
	defer func() {
		metrics.InFlight(-1)
		c.logAccess(sw.status)
	}()
	c.run()
	if c.abort {
		// A body that was cut short after the headers went out cannot be
		// told from a complete one by a chunked reader: close the connection.
		panic(http.ErrAbortHandler)
	}
}

// run takes the request through the entry limits, parses it and serves it.
// Every path ends in finish.
func (c *Call) run() {
	h := c.H
	defer c.finish()

	// The body is buffered before authentication, so its bytes are charged
	// to the shared byte budget while it arrives.
	body, res, lerr := limits.ReadBody(c.R, h.Limits, h.Budget)
	if lerr != nil {
		if lerr.Busy {
			c.fail(overloaded("request byte budget is full"))
			return
		}
		c.fail(Reject(lerr.Status, lerr.Code, lerr.Param, lerr.Message))
		return
	}
	defer res.Release()
	c.Body = body
	release, ok := h.Permits.TryAcquire()
	if !ok {
		c.fail(overloaded("no free stream permit"))
		return
	}
	defer release()

	if rj := c.prepare(); rj != nil {
		c.fail(rj)
		return
	}
	reservation, err := h.Writer.Reserve(int64(len(body)))
	if err != nil {
		rj := overloaded("accounting queue is full")
		rj.reason += ": " + err.Error()
		c.fail(rj)
		return
	}
	c.reservation = reservation
	c.serve()
}

// prepare reads the settings version and the body and decides whether
// serving may take the request. It writes nothing anywhere.
func (c *Call) prepare() *Rejection {
	h := c.H
	v, fresh := h.Store.Admitting(time.Now())
	if v == nil || !fresh {
		return Unavailable("no fresh settings version")
	}
	c.V = v
	h.Observe(v)
	if rj := c.parseRequest(); rj != nil {
		return rj
	}
	if rj := c.readControls(); rj != nil {
		return rj
	}
	return c.API.Begin(c)
}

// ParseBody decodes a JSON object. Invalid JSON and non-object values are
// client errors rejected before authorization or provider routing. Numbers
// decode as json.Number so large integers keep their digits.
func ParseBody(body []byte) (map[string]any, *Rejection) {
	if len(body) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		rj := InvalidInput("Invalid JSON payload: " + err.Error())
		rj.reason = "invalid JSON body"
		return nil, rj
	}
	if _, err := dec.Token(); err != io.EOF {
		rj := InvalidInput("Invalid JSON payload: unexpected data after the JSON value")
		rj.reason = "invalid JSON body"
		return nil, rj
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		rj := InvalidInput("Request body must be a JSON object")
		rj.reason = "body is not a JSON object"
		return nil, rj
	}
	return obj, nil
}

// Truthy reports whether a decoded JSON value is set: true, a non-zero
// number, or a non-empty string, list or object.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	}
	return true
}

// writeBody sends a complete JSON response.
func writeBody(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
