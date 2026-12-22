package router

import (
	"context"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/metrics"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// maxCooldown caps every cooldown: a provider reset or Retry-After. A
// provider can send a reset of days or years; without a cap one bad header
// would keep a deployment out of rotation for that long.
const maxCooldown = 24 * time.Hour

// failureWindow is how long the in-memory success and failure counters of a
// deployment count: the failure thresholds are per minute. The counters live
// in process memory only.
const failureWindow = time.Minute

// Failure describes one failed attempt.
type Failure struct {
	// Status is the status the client would see: the provider status, 408
	// for a timeout, 500 for a connection failure. 0 means no status.
	Status int
	// Connection is true when the provider could not be reached or the
	// connection broke; such failures never start a cooldown.
	Connection bool
	// RetryAfter is normalized provider reset seconds, a raw Retry-After, or "".
	RetryAfter string
}

// counter is one in-memory counter with a fixed expiry: the first TTL
// holds while the counter is live.
type counter struct {
	n       float64
	expires time.Time
}

// increment adds one to m[key]. The caller holds r.mu.
func (r *Router) increment(m map[string]counter, key string, ttl time.Duration) float64 {
	now := r.now()
	c, ok := m[key]
	if !ok || !now.Before(c.expires) {
		c = counter{expires: now.Add(ttl)}
	}
	c.n++
	m[key] = c
	r.sweep(now)
	return c.n
}

// get returns m[key] or 0 when missing or expired. The caller holds r.mu.
func (r *Router) get(m map[string]counter, key string) float64 {
	c, ok := m[key]
	if !ok || !r.now().Before(c.expires) {
		return 0
	}
	return c.n
}

// sweep drops expired entries once a minute so ids of removed deployments
// do not stay forever. The caller holds r.mu.
func (r *Router) sweep(now time.Time) {
	if now.Sub(r.lastSweep) < time.Minute {
		return
	}
	r.lastSweep = now
	for _, m := range []map[string]counter{r.fails, r.successes} {
		for k, c := range m {
			if !now.Before(c.expires) {
				delete(m, k)
			}
		}
	}
	for k, until := range r.cooldowns {
		if !now.Before(until) {
			delete(r.cooldowns, k)
		}
	}
}

// coolingUntil returns the ids among ids that are cooling down, with the end
// of their cooldown. It also keeps the deployment_state gauge current.
func (r *Router) coolingUntil(ctx context.Context, ids []string) map[string]time.Time {
	out := map[string]time.Time{}
	if len(ids) == 0 {
		return out
	}
	now := r.now()
	r.mu.Lock()
	for _, id := range ids {
		if until, ok := r.cooldowns[id]; ok && now.Before(until) {
			out[id] = until
		}
	}
	r.mu.Unlock()
	r.reportState(ids, out)
	return out
}

// reportState sets the deployment_state gauge of every id whose state
// changed since it was last reported.
func (r *Router) reportState(ids []string, cooling map[string]time.Time) {
	r.mu.Lock()
	var changed []string
	for _, id := range ids {
		_, cool := cooling[id]
		if r.cooling[id] != cool {
			r.cooling[id] = cool
			changed = append(changed, id)
		}
	}
	r.mu.Unlock()
	for _, id := range changed {
		_, cool := cooling[id]
		metrics.DeploymentState(id, cool)
	}
}

// retryAfterSeconds reads a Retry-After header: whole seconds, or an HTTP
// date minus now truncated to seconds, else -1.
func retryAfterSeconds(header string, now time.Time) int {
	h := strings.TrimSpace(header)
	if h == "" {
		return -1
	}
	if n, err := strconv.Atoi(h); err == nil {
		return n
	}
	t, err := http.ParseTime(h)
	if err != nil {
		t, err = mail.ParseDate(h)
	}
	if err != nil {
		return -1
	}
	return int(t.Sub(now).Seconds())
}

// shouldRetryStatus reports whether a status is worth another attempt.
func shouldRetryStatus(status int) bool {
	return status == 408 || status == 409 || status == 429 || status >= 500
}

// cooldownRequired reports whether a failure can start a cooldown at all.
// Connection failures and failures without a status never do; among client
// errors only 401, 404, 408 and 429 do.
func cooldownRequired(f Failure) bool {
	if f.Connection || f.Status == 0 {
		return false
	}
	if f.Status >= 400 && f.Status < 500 {
		return f.Status == 429 || f.Status == 401 || f.Status == 408 || f.Status == 404
	}
	return true
}

// cooldownReason labels a failure for the cooldowns_total metric and the
// stored record.
func cooldownReason(f Failure) metrics.CooldownReason {
	switch {
	case f.Connection:
		return metrics.CooldownConnection
	case f.Status == http.StatusTooManyRequests:
		return metrics.CooldownRateLimited
	case f.Status == http.StatusRequestTimeout:
		return metrics.CooldownTimeout
	case f.Status == http.StatusUnauthorized || f.Status == http.StatusForbidden:
		return metrics.CooldownAuth
	case f.Status == http.StatusNotFound:
		return metrics.CooldownNotFound
	case f.Status >= 500:
		return metrics.CooldownUpstreamError
	}
	return "other"
}

// Failed records a failed attempt on dep and returns the model's health for
// the retry decision: it counts the failure, then maybe puts the deployment
// in cooldown.
func (r *Router) Failed(ctx context.Context, v *settings.Version, req Request, dep *settings.Deployment, f Failure) Health {
	c := r.config(v)
	rs := &v.Router
	now := r.now()

	// A known rate-limit reset takes priority over the traffic thresholds. A
	// deployment override may lengthen the reset but not shorten it.
	reset := retryAfterSeconds(f.RetryAfter, now)
	knownReset := f.Status == http.StatusTooManyRequests && reset > 0
	ttc := rs.Cooldown
	if s, ok := seconds(dep.Params["cooldown"]); ok && s >= 0 {
		ttc = duration(s)
	} else if reset >= 0 {
		ttc = duration(float64(reset))
	}
	if knownReset && ttc < duration(float64(reset)) {
		ttc = duration(float64(reset))
	}
	ttc = min(ttc, maxCooldown)

	r.mu.Lock()
	r.increment(r.fails, dep.ID, failureWindow)
	cool := r.cooldownAllowed(c, dep, f, ttc) && (knownReset || r.shouldCooldown(c, dep, f))
	r.mu.Unlock()
	if cool {
		r.addCooldown(ctx, dep.ID, f, ttc, now)
	}
	return r.health(ctx, c, req)
}

// cooldownAllowed reports whether a failure may cool dep down at all.
func (r *Router) cooldownAllowed(c *config, dep *settings.Deployment, f Failure, ttc time.Duration) bool {
	if c.v.Deployment(dep.ID) == nil || ttc <= 0 {
		return false
	}
	if c.v.Router.DisableCooldowns || !cooldownRequired(f) {
		return false
	}
	return !c.wildcardIDs[dep.ID]
}

// shouldCooldown decides from the failures of the current minute. The
// caller holds r.mu.
//
// A deployment cools down when:
//   - the provider rate-limited it and the group has other deployments;
//   - the failure is not retryable (401, 404);
//   - it is the only deployment of its group and every call of the minute
//     failed, with at least SingleDeploymentTraffic calls;
//   - otherwise, more than AllowedFails calls failed this minute and the failed
//     share is above FailureThreshold, or at least MinimumRequests calls were
//     made and the failed share is above FailureThreshold.
func (r *Router) shouldCooldown(c *config, dep *settings.Deployment, f Failure) bool {
	rs := &c.v.Router
	single := len(c.v.DeploymentsFor(dep.Group)) == 1
	fails := r.get(r.fails, dep.ID)
	total := fails + r.get(r.successes, dep.ID)
	share := 0.0
	if total > 0 {
		share = fails / total
	}
	switch {
	case f.Status == http.StatusTooManyRequests && !single:
		return true
	case !shouldRetryStatus(f.Status):
		return true
	case single:
		return share == 1.0 && total >= float64(rs.SingleDeploymentTraffic)
	case share > rs.FailureThreshold && fails > float64(rs.AllowedFails):
		return true
	}
	return share > rs.FailureThreshold && total >= float64(rs.MinimumRequests)
}

// addCooldown starts a cooldown of ttc for the deployment. A new failure
// replaces the cooldown, even a longer one.
func (r *Router) addCooldown(ctx context.Context, id string, f Failure, ttc time.Duration, now time.Time) {
	r.mu.Lock()
	until, live := r.cooldowns[id]
	live = live && now.Before(until)
	r.cooldowns[id] = now.Add(ttc)
	if !live {
		r.cooling[id] = true
	}
	r.mu.Unlock()
	if !live {
		metrics.Cooldown(id, cooldownReason(f))
		metrics.DeploymentState(id, true)
	}
}

// health counts the model's valid deployments and those not cooling down.
func (r *Router) health(ctx context.Context, c *config, req Request) Health {
	res, err := c.resolve(req)
	if err != nil {
		return Health{}
	}
	deps := valid(res.deps)
	cooling := r.coolingUntil(ctx, idsOf(deps))
	h := Health{All: len(deps)}
	for _, d := range deps {
		if _, cool := cooling[d.ID]; !cool {
			h.Healthy++
		}
	}
	return h
}
