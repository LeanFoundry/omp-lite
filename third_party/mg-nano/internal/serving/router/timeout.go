package router

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// defaultRequestTimeout applies when neither the request, the deployment, the
// router section nor gateway.request_timeout set a timeout.
const defaultRequestTimeout = 110 * time.Second

// TimeoutInput holds the request fields that choose the timeout.
type TimeoutInput struct {
	// Stream is the body's "stream" flag.
	Stream bool
	// Timeout, RequestTimeout and StreamTimeout are the body's "timeout",
	// "request_timeout" and "stream_timeout" values as decoded JSON (nil
	// when absent). They win over the deployment. Values that are not
	// numbers of seconds or duration strings are ignored.
	Timeout, RequestTimeout, StreamTimeout any
}

// MaxClientTimeout is the largest per-attempt timeout, in seconds, a
// request body may select. It keeps a client from holding provider
// connections open indefinitely and from overflowing time.Duration.
const MaxClientTimeout = 24 * 60 * 60

// ValidateClientTimeouts rejects request-selected timeouts that are not a
// finite number of seconds in [0, MaxClientTimeout]. 0 means "not set";
// values that are not seconds are ignored.
func ValidateClientTimeouts(in TimeoutInput) error {
	for _, f := range []struct {
		name string
		v    any
	}{{"timeout", in.Timeout}, {"request_timeout", in.RequestTimeout}, {"stream_timeout", in.StreamTimeout}} {
		n, ok := seconds(f.v)
		if !ok {
			continue
		}
		if math.IsNaN(n) || n < 0 || n > MaxClientTimeout {
			return fmt.Errorf("%s must be a number of seconds between 0 and %d", f.name, MaxClientTimeout)
		}
	}
	return nil
}

// firstSet returns the position and value, in seconds, of the first entry
// that is a number other than 0.
func firstSet(values ...any) (int, float64, bool) {
	for i, v := range values {
		if n, ok := seconds(v); ok && n != 0 {
			return i, n, true
		}
	}
	return 0, 0, false
}

// Timeout returns the per-attempt timeout for dep. For a stream: the
// request's stream_timeout, the deployment's stream_timeout param, the
// router section's stream_timeout; if none is set, the non-stream value:
// timeout or request_timeout from the request, then the deployment's
// timeout or request_timeout param, the router section's timeout, and
// gateway.request_timeout.
//
// text is the chosen value in seconds, for the x-mg-timeout header.
//
// The value applies per phase, not as a total: connect, time to response
// headers, and the longest gap between body reads may each take this long.
// The handler should use it as http.Transport-style header and idle-read
// limits, not as a context deadline for the whole stream.
//
// fromClient is true when the request body chose the value. Its expiry is
// the client's own deadline and says nothing about the deployment's health.
// Callers must run ValidateClientTimeouts on in first.
func (r *Router) Timeout(v *settings.Version, dep *settings.Deployment, in TimeoutInput) (d time.Duration, text string, fromClient bool) {
	rs := &v.Router
	i, secs, ok := 0, 0.0, false
	if in.Stream {
		i, secs, ok = firstSet(in.StreamTimeout, dep.Params["stream_timeout"], rs.StreamTimeout.Seconds())
		fromClient = ok && i == 0
	}
	if !ok {
		i, secs, ok = firstSet(in.Timeout, in.RequestTimeout, dep.Params["timeout"], dep.Params["request_timeout"],
			rs.Timeout.Seconds(), v.Gateway.RequestTimeout.Seconds())
		fromClient = ok && i < 2
	}
	if !ok {
		secs = defaultRequestTimeout.Seconds()
	}
	return duration(secs), strconv.FormatFloat(secs, 'f', -1, 64), fromClient
}
