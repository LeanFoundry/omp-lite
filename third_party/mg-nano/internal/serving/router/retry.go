package router

import (
	"math"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// Retry decides, failure by failure, whether one client request is tried
// again. A Retry belongs to one request and is not safe for concurrent use.
type Retry struct {
	r          *Router
	cfg        *config
	numRetries int
	// all is the deployment count seen at the first failure; it is kept for
	// the whole loop.
	all      int
	failures int
}

// Decision is what to do after a failed attempt.
type Decision struct {
	// Retry is true when another attempt should be made.
	Retry bool
	// Wait is how long to sleep before that attempt.
	Wait time.Duration
	// Reason says why there is no retry, for logs.
	Reason string
}

// NewRetry starts the retry state for one request. The retry count is the
// router section's retries.
func (r *Router) NewRetry(v *settings.Version) *Retry {
	c := r.config(v)
	return &Retry{r: r, cfg: c, numRetries: v.Router.Retries}
}

// Next records one failed attempt and returns whether to try again. h is
// the Health that Failed returned for this attempt.
func (s *Retry) Next(f Failure, h Health) Decision {
	s.failures++
	// Retrying a rate-limited request cannot help when nothing is healthy.
	if f.Status == 429 && h.Healthy <= 0 {
		return Decision{Reason: "no healthy deployments"}
	}
	if s.failures == 1 {
		s.all = h.All
	}
	if reason := s.shouldRetryThisError(f, h); reason != "" {
		return Decision{Reason: reason}
	}
	if s.failures == 1 {
		if s.numRetries <= 0 {
			return Decision{Reason: "retries is 0"}
		}
		return Decision{Retry: true, Wait: s.sleep(f, s.numRetries, h)}
	}
	attempt := s.failures - 2
	if attempt >= s.numRetries-1 {
		return Decision{Reason: "retries exhausted"}
	}
	return Decision{Retry: true, Wait: s.sleep(f, s.numRetries-attempt-1, h)}
}

// shouldRetryThisError returns why the error must not be retried, or "".
func (s *Retry) shouldRetryThisError(f Failure, h Health) string {
	if f.Status != 0 && !shouldRetryStatus(f.Status) && f.Status != 401 && f.Status != 403 {
		return "status is not retryable"
	}
	if f.Status == 401 && s.all <= 1 {
		return "authentication error with a single deployment"
	}
	if h.Healthy <= 0 {
		return "no healthy deployments"
	}
	return ""
}

// sleep is the wait before the next attempt: none when other healthy
// deployments exist, except for a single-deployment model, which backs off.
func (s *Retry) sleep(f Failure, remaining int, h Health) time.Duration {
	if s.all != 1 && h.Healthy > 0 {
		return 0
	}
	return s.backoff(f, remaining)
}

// backoff is a Retry-After of 1-60 s plus jitter, else the initial wait
// doubled per retry so far, capped at the longest wait, plus jitter.
func (s *Retry) backoff(f Failure, remaining int) time.Duration {
	rs := &s.cfg.v.Router.Retry
	jitter := rs.Jitter * s.r.rand()
	var wait float64
	if ra := retryAfterSeconds(f.RetryAfter, s.r.now()); ra > 0 && ra <= 60 {
		wait = float64(ra) + jitter
	} else {
		n := s.numRetries - remaining
		wait = rs.Initial.Seconds() * math.Pow(2, float64(n))
		wait = math.Min(wait, rs.Max.Seconds()) + jitter
	}
	return duration(wait)
}
