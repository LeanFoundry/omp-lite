// Package router picks the deployment for a request and decides cooldowns,
// retries, timeouts and per-deployment concurrency, all from the router
// section of the current settings version.
//
// The request handler uses it like this for every attempt:
//
//	retry := r.NewRetry(v)
//	for {
//		dep, err := r.Pick(ctx, v, req)      // *Error: answer the client
//		release, err := r.Slot(ctx, v, dep)  // hold until response headers
//		... call the provider with r.Timeout(v, dep, in) ...
//		release()
//		if ok { r.Succeeded(dep); break }
//		health := r.Failed(ctx, v, req, dep, failure)
//		d := retry.Next(failure, health)
//		if !d.Retry { answer with the last error; break }
//		sleep d.Wait (honoring ctx)
//	}
//
// After the retries of a group are used up the handler tries the groups that
// Fallbacks returns, in order.
//
// Cooldowns and failure counters live in memory, per process.
package router

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// Options configures a Router.
type Options struct {
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
	// Rand returns a number in [0, 1). Nil means math/rand/v2.Float64.
	Rand func() float64
}

// Router holds the cooldown state and per-deployment semaphores. One Router
// serves all settings versions; it is safe for concurrent use.
type Router struct {
	now  func() time.Time
	rand func() float64

	cfg atomic.Pointer[configCache]

	mu sync.Mutex
	// cooldowns holds the end of each cooldown this process knows of.
	cooldowns map[string]time.Time
	// cooling is the state last reported to the deployment_state gauge.
	cooling   map[string]bool
	fails     map[string]counter
	successes map[string]counter
	slots     map[slotKey]chan struct{}
	lastSweep time.Time
}

// New returns a Router.
func New(o Options) (*Router, error) {
	r := &Router{
		now:       o.Now,
		rand:      o.Rand,
		cooldowns: map[string]time.Time{},
		cooling:   map[string]bool{},
		fails:     map[string]counter{},
		successes: map[string]counter{},
		slots:     map[slotKey]chan struct{}{},
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.rand == nil {
		r.rand = rand.Float64
	}
	return r, nil
}

// configCache holds the parsed settings of the newest version and of the
// one before it. After a reload, calls that started on the old version keep
// running next to calls on the new one; a single slot would make them evict
// each other and rebuild the config on every router call.
type configCache struct {
	cur, prev *config
}

// config returns the parsed settings for v, reusing the cached result for
// the newest two versions.
func (r *Router) config(v *settings.Version) *config {
	cache := r.cfg.Load()
	if cache != nil {
		if cache.cur.v == v {
			return cache.cur
		}
		if cache.prev != nil && cache.prev.v == v {
			return cache.prev
		}
	}
	c := buildConfig(v)
	switch {
	case cache == nil:
		r.cfg.Store(&configCache{cur: c})
	case v.Generation > cache.cur.v.Generation:
		r.cfg.Store(&configCache{cur: c, prev: cache.cur})
	default:
		// A call from an older version must not evict the newest one.
		r.cfg.Store(&configCache{cur: cache.cur, prev: c})
	}
	return c
}

// Request is what Pick needs from the client request.
type Request struct {
	// Model is the body's "model" field.
	Model string
	// TeamID is the key's team, or "" for none.
	TeamID string
	// KeyHash identifies the authenticated API key, never its raw secret.
	KeyHash string
	// SessionID is the verified client session marker, or "" when absent.
	SessionID string
	// Failed lists the IDs of deployments whose attempt for this request
	// already failed. Pick ignores it and chooses among all healthy
	// deployments.
	Failed []string
	// Only, when set, narrows the model's deployments to those it accepts,
	// for Pick, Candidates and the health Failed reports.
	Only func(*settings.Deployment) bool
}

// ErrUnknownModel is wrapped by the *Error Pick returns when no deployment
// serves the requested model name.
var ErrUnknownModel = errors.New("router: unknown model")

// ErrNoDeployments is wrapped by the *Error Pick returns when the model is
// known but no deployment can take the request: all are cooling down or
// invalid.
var ErrNoDeployments = errors.New("router: no deployments available")

// Error is a routing failure the handler reports to the client.
type Error struct {
	// Status is the HTTP status for the client.
	Status int
	// Code is the machine code: model_not_found or no_healthy_deployment.
	Code string
	// Message is the client-facing text.
	Message string
	// RetryAfter is how long until the first cooling deployment of the model
	// is available again, rounded up to whole seconds; 0 when none cools down.
	RetryAfter time.Duration
	kind       error
}

// Error implements error.
func (e *Error) Error() string { return e.Message }

// Unwrap returns ErrUnknownModel or ErrNoDeployments.
func (e *Error) Unwrap() error { return e.kind }

// Fallbacks returns the groups to try, in order, after the retries of the
// requested model are used up. The model may be an alias.
func (r *Router) Fallbacks(v *settings.Version, model string) []string {
	if target, ok := v.Router.Aliases[model]; ok {
		model = target
	}
	return v.Router.Fallbacks[model]
}

// Candidates returns every deployment Pick could choose for req, ignoring
// cooldowns and order, so the caller can check them before it commits to
// the request. Invalid and disabled deployments are excluded. The error is
// the one Pick would return for a model that does not resolve.
func (r *Router) Candidates(v *settings.Version, req Request) ([]*settings.Deployment, error) {
	res, err := r.config(v).resolve(req)
	if err != nil {
		return nil, err
	}
	return valid(res.deps), nil
}

// valid drops deployments serving cannot use: invalid ones and those an
// admin disabled.
func valid(deps []*settings.Deployment) []*settings.Deployment {
	out := make([]*settings.Deployment, 0, len(deps))
	for _, d := range deps {
		if d.Invalid == "" && !d.Info.Disabled {
			out = append(out, d)
		}
	}
	return out
}

// Pick resolves req.Model and chooses one deployment.
//
// It does not exclude deployments already tried by this request: every
// retry picks again among all healthy deployments. Invalid deployments are
// excluded before cooldown and order selection. For a wildcard match the
// returned deployment is a copy whose Model has the wildcard filled in.
func (r *Router) Pick(ctx context.Context, v *settings.Version, req Request) (*settings.Deployment, error) {
	res, err := r.config(v).resolve(req)
	if err != nil {
		return nil, err
	}
	cands := valid(res.deps)
	cooling := r.coolingUntil(ctx, idsOf(cands))
	healthy := cands[:0:0]
	for _, d := range cands {
		if _, cool := cooling[d.ID]; !cool {
			healthy = append(healthy, d)
		}
	}
	healthy = orderFilter(healthy)
	if len(healthy) == 0 {
		return nil, r.noDeployments(res.model, cooling)
	}
	return r.shuffle(healthy), nil
}

// orderFilter keeps the deployments with the lowest Info.Order; deployments
// without an order are dropped when any has one.
func orderFilter(deps []*settings.Deployment) []*settings.Deployment {
	minOrder, found := 0.0, false
	for _, d := range deps {
		if o := d.Info.Order; o != nil && (!found || *o < minOrder) {
			minOrder, found = *o, true
		}
	}
	if !found {
		return deps
	}
	out := deps[:0:0]
	for _, d := range deps {
		if o := d.Info.Order; o != nil && *o == minOrder {
			out = append(out, d)
		}
	}
	return out
}

func idsOf(deps []*settings.Deployment) []string {
	ids := make([]string, len(deps))
	for i, d := range deps {
		ids[i] = d.ID
	}
	return ids
}

// noDeployments builds the error for a model whose deployments are all
// cooling down or invalid. cooling maps the cooling deployments to the end of
// their cooldown.
func (r *Router) noDeployments(model string, cooling map[string]time.Time) *Error {
	var wait time.Duration
	now := r.now()
	first := true
	for _, until := range cooling {
		if d := until.Sub(now); first || d < wait {
			wait, first = d, false
		}
	}
	msg := "No healthy deployment is available for model `" + model + "`."
	if len(cooling) > 0 {
		wait = ceilSeconds(wait)
		msg += " Retry in " + strconv.FormatInt(int64(wait/time.Second), 10) + " seconds."
	}
	return &Error{
		Status:     503,
		Code:       "no_healthy_deployment",
		Message:    msg,
		RetryAfter: wait,
		kind:       ErrNoDeployments,
	}
}

// ceilSeconds rounds d up to whole seconds, at least one second.
func ceilSeconds(d time.Duration) time.Duration {
	if d > time.Duration(math.MaxInt64)-time.Second {
		return d - d%time.Second
	}
	s := (d + time.Second - 1) / time.Second
	return max(s, 1) * time.Second
}

// Health is the deployment count the retry logic sees after a failure.
type Health struct {
	// Healthy is the number of the model's deployments not cooling down.
	Healthy int
	// All is the number of the model's valid deployments.
	All int
}

// Succeeded records a successful attempt for the cooldown decision.
func (r *Router) Succeeded(dep *settings.Deployment) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.increment(r.successes, dep.ID, failureWindow)
}
