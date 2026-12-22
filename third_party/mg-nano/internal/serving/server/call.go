package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/accounting"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/authz"
	"github.com/LeanFoundry/mg-nano/internal/serving/metrics"
	"github.com/LeanFoundry/mg-nano/internal/serving/router"
	"github.com/LeanFoundry/mg-nano/internal/serving/sessionid"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
	"github.com/LeanFoundry/mg-nano/internal/serving/sse"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// Call is the state of one request serving handles.
type Call struct {
	H *Handler
	// API is the inbound API of the route; nil for a route without one
	// (GET /v1/models).
	API   API
	w     http.ResponseWriter
	sw    *statusWriter
	R     *http.Request
	ID    string // x-mg-request-id
	Start time.Time

	Body  []byte
	Obj   map[string]any
	Model string
	// RequestedModel is the exact model name supplied by the client.
	RequestedModel string
	// Group is the model group the request resolves to; Model before the
	// key is known.
	Group  string
	Stream bool
	V      *settings.Version

	reservation *accounting.Reservation
	Principal   authz.Principal
	authed      bool
	auth        *authz.Auth
	admission   *authz.Admission
	clientIP    string

	// Request controls read from the headers and the body.
	tags      []string
	metadata  map[string]any
	timeouts  router.TimeoutInput
	sessionID string

	// candidates are the deployments the request may be routed to, over its
	// group and the fallback groups; unusable holds the fallback candidates
	// this request cannot use.
	candidates []*settings.Deployment
	unusable   map[string]*Rejection

	// Attempt state.
	Dep         *settings.Deployment
	Family      string
	Attempts    int
	groupsTried int
	Usage       stream.Usage
	timeoutText string
	// attemptStart is the start of the running attempt, zero between
	// attempts; upstreamDone is the time of the attempts that ended.
	attemptStart time.Time
	upstreamDone time.Duration
	lastAttempt  time.Duration
	firstToken   time.Time
	// callStart is the start of the latest attempt; it stays set after the
	// attempt ends, for the access log.
	callStart time.Time

	// Result. ok is completed provider work, even when delivery to the
	// client failed afterwards.
	ok                bool
	canceled          bool
	clientWriteFailed bool
	// abort closes the client connection once the call ends: a non-JSON body
	// failed after its headers were sent.
	abort bool
	// streaming is set once the body of the answer started to go out, an
	// event stream. A call cut after that point is charged for
	// the usage the provider reported.
	streaming bool
	committed bool
	rj        *Rejection
	last      *Rejection

	// cost and priced are the cost of the final usage once it is known: cost
	// is what the customer is charged, listCost the provider cost, margin the
	// margin amount in cost and marginPercent the markup applied.
	cost          float64
	listCost      float64
	margin        float64
	marginPercent float64
	priced        bool

	// Access log state: the reason and quietness of a rejection.
	rejectReason string
	quiet        bool
}

// route is the metrics route label and call type of the request.
func (c *Call) route() string {
	if c.API == nil {
		return "models"
	}
	return c.API.Route()
}

// errorBody renders rj in the error format of the route and returns the
// status to send. A request without an API (GET /v1/models) speaks OpenAI.
func (c *Call) errorBody(rj *Rejection) (int, []byte) {
	if c.API == nil {
		return OpenAIErrorBody(rj)
	}
	return c.API.ErrorBody(rj)
}

// serve runs everything after admission parsing. The request is serving's
// from here on: every path ends in finish.
func (c *Call) serve() {
	h := c.H
	ctx := c.R.Context()

	areq := authz.Request{
		Route: c.R.URL.Path, Method: c.R.Method, Headers: c.R.Header,
		Body: c.Obj, Model: c.Model, PeerIP: peerIP(c.R),
	}
	c.clientIP = h.Authz.ClientIP(c.V, areq)

	auth, err := h.Authz.Authenticate(ctx, c.V, areq)
	if err != nil {
		c.denied(err)
		return
	}
	c.auth, c.Principal, c.authed = auth, auth.Principal, true
	if auth.Group != "" {
		c.Group = auth.Group
	}
	c.tags = mergeTags(c.tags, c.Principal.Tags)
	if rj := c.checkCandidates(); rj != nil {
		c.fail(rj)
		return
	}
	c.runGroups(ctx)
}

// denied records an authorization or limiter rejection.
func (c *Call) denied(err error) {
	var d *authz.Denial
	if !errors.As(err, &d) {
		c.H.Log.Error("authorization failed", "request_id", c.ID, "err", err)
		c.fail(internalError())
		return
	}
	if d.Cause != nil {
		c.H.Log.Warn("authorization store unavailable", "request_id", c.ID, "err", d.Cause)
	}
	if d.Principal != nil {
		c.Principal, c.authed = *d.Principal, true
		c.tags = mergeTags(c.tags, c.Principal.Tags)
	}
	c.fail(fromDenial(d))
}

func internalError() *Rejection {
	rj := Reject(http.StatusInternalServerError, CodeInternalError, "", "modelgateway hit an internal error")
	return rj
}

// routerRequest is the router's view of the request for one model group: the
// group's deployments of a mode this route serves, so a group whose
// deployments have different modes serves each route with its own.
func (c *Call) routerRequest(group string) router.Request {
	return router.Request{Model: group, TeamID: c.Principal.TeamID, KeyHash: c.Principal.KeyHash, SessionID: c.sessionID, Only: c.servesMode}
}

// servesMode reports whether deployment d has a mode of this route.
func (c *Call) servesMode(d *settings.Deployment) bool {
	return slices.ContainsFunc(c.API.Modes(), d.Info.Mode.Has)
}

// checkCandidates resolves the deployments the request may be routed to and
// checks that each of its group can serve this request. A deployment of a
// fallback group that cannot is remembered and skipped when picked: it must
// not block requests the requested group can serve.
func (c *Call) checkCandidates() *Rejection {
	h := c.H
	groups := append([]string{c.Group}, h.Router.Fallbacks(c.V, c.Group)...)
	seen := map[string]bool{}
	for i, group := range groups {
		deps, err := h.Router.Candidates(c.V, c.routerRequest(group))
		if err != nil {
			if i > 0 {
				continue
			}
			// A group that has deployments, none of this route's mode, is
			// refused with the mode of its first deployment.
			all := c.routerRequest(group)
			all.Only = nil
			if other, aerr := h.Router.Candidates(c.V, all); aerr == nil && len(other) > 0 {
				return c.checkDeployment(other[0])
			}
			var re *router.Error
			if errors.As(err, &re) {
				return fromRouter(re)
			}
			h.Log.Error("routing failed", "request_id", c.ID, "err", err)
			return internalError()
		}
		for _, d := range deps {
			if seen[d.ID] {
				continue
			}
			seen[d.ID] = true
			if rj := c.checkDeployment(d); rj != nil {
				if i == 0 {
					return rj
				}
				if c.unusable == nil {
					c.unusable = map[string]*Rejection{}
				}
				c.unusable[d.ID] = rj
				continue
			}
			c.candidates = append(c.candidates, d)
		}
	}
	return nil
}

// checkDeployment says whether deployment d can serve this request.
func (c *Call) checkDeployment(d *settings.Deployment) *Rejection {
	if !slices.ContainsFunc(c.API.Modes(), d.Info.Mode.Has) {
		mode := strings.Join(d.Info.Mode, ", ")
		if mode == "" {
			mode = settings.ModeChat
		}
		return Unsupported("model", "model "+d.Group+" has mode "+mode+" and cannot serve this route")
	}
	name := c.API.Family(d)
	fam, ok := c.H.Families[FamilyKey{API: c.API.Name(), Family: name}]
	if !ok {
		return Unsupported("model", "the provider of model "+c.Group+" cannot serve this route")
	}
	if err := fam.Check(d); err != nil {
		return Unsupported("model", "model "+d.Group+" cannot serve this route: "+err.Error())
	}
	return c.API.CheckDeployment(c, d, name)
}

// runGroups tries the requested group, then its fallback groups in order,
// until a response is delivered or a failure ends the request.
func (c *Call) runGroups(ctx context.Context) {
	h := c.H
	areq := &adapter.Request{API: c.API.Name(), Body: c.Body, ContentType: "application/json", Model: c.Model, Stream: c.Stream, Header: c.R.Header, SessionID: c.sessionID}
	groups := append([]string{c.Group}, h.Router.Fallbacks(c.V, c.Group)...)
	for _, group := range groups {
		if c.runGroup(ctx, group, areq) {
			return
		}
	}
	if c.last == nil {
		c.last = internalError()
	}
	c.fail(c.last)
}

// runGroup picks deployments of one group and calls the provider until a
// response is delivered, the retries are used up, or the request ends. It
// returns false only when the group failed in a way the next fallback group
// may fix; c.last then holds the failure.
func (c *Call) runGroup(ctx context.Context, group string, areq *adapter.Request) (done bool) {
	h := c.H
	rreq := c.routerRequest(group)
	retry := h.Router.NewRetry(c.V)
	attempted := false
	for {
		dep, err := h.Router.Pick(ctx, c.V, rreq)
		if err != nil {
			if ctx.Err() != nil {
				c.canceled = true
				return true
			}
			var re *router.Error
			if errors.As(err, &re) {
				c.last = fromRouter(re)
				return false
			}
			h.Log.Error("routing failed", "request_id", c.ID, "err", err)
			c.fail(internalError())
			return true
		}
		if rj := c.unusable[dep.ID]; rj != nil {
			c.last = rj
			return false
		}
		c.Dep = dep
		c.Family = c.API.Family(dep)
		fam := h.Families[FamilyKey{API: c.API.Name(), Family: c.Family}]
		if rj := c.admit(ctx, dep); rj != nil {
			c.fail(rj)
			return true
		}
		releaseSlot, err := h.Router.Slot(ctx, c.V, dep)
		if err != nil {
			c.canceled = true
			return true
		}
		timeout, timeoutText, clientTimeout := h.Router.Timeout(c.V, dep, c.timeouts)
		c.timeoutText = timeoutText
		pt := newPhaseTimer(ctx, timeout)
		if !attempted {
			attempted = true
			c.groupsTried++
		}
		c.Attempts++
		c.attemptStart = time.Now()
		c.callStart = c.attemptStart
		resp, err := fam.Adapter.Start(pt, h.Client, &adapter.Attempt{
			ID: c.ID + "-" + strconv.Itoa(c.Attempts), Deployment: dep, Request: areq, Timeout: timeout,
		})
		releaseSlot()
		if err == nil {
			c.deliver(ctx, pt, resp)
			timedOut := pt.Expired()
			pt.Stop()
			_ = resp.Close()
			c.endAttempt()
			switch {
			case c.ok:
				h.Router.Succeeded(dep)
				metrics.Upstream(dep.ID, dep.Provider, metrics.UpstreamSuccess, c.lastAttempt)
			case c.canceled:
			case timedOut:
				metrics.Upstream(dep.ID, dep.Provider, metrics.UpstreamTimeout, c.lastAttempt)
			default:
				metrics.Upstream(dep.ID, dep.Provider, metrics.UpstreamError, c.lastAttempt)
			}
			return true
		}
		timedOut := pt.Expired()
		pt.Stop()
		c.endAttempt()
		pe, ok := adapter.AsProviderError(err)
		if !ok {
			h.Log.Error("adapter failed", "request_id", c.ID, "deployment", dep.ID, "err", err)
			c.fail(internalError())
			return true
		}
		if pe.ClientInput {
			// Translation failed before provider contact. This says nothing
			// about deployment health and is never retried.
			c.fail(fromProvider(pe))
			return true
		}
		if pe.Canceled() || ctx.Err() != nil {
			c.canceled = true
			return true
		}
		timedOut = timedOut || pe.Code == adapter.CodeUpstreamTimeout
		rj := fromProvider(pe)
		rf := routerFailure(pe, timedOut)
		metrics.Upstream(dep.ID, dep.Provider, upstreamOutcome(pe, timedOut), c.lastAttempt)
		if timedOut && clientTimeout {
			// The client chose this deadline. Its expiry says nothing about
			// the deployment, so it neither counts toward a cooldown nor
			// justifies a retry with the same deadline.
			c.fail(rj)
			return true
		}
		health := h.Router.Failed(ctx, c.V, rreq, dep, rf)
		if pe.MaybeSent {
			// The provider may have done the work: never replay it.
			c.fail(rj)
			return true
		}
		decision := retry.Next(rf, health)
		if !decision.Retry {
			c.last = rj
			return false
		}
		h.Log.Warn("provider attempt failed, retrying", "request_id", c.ID, "model", c.Model, "deployment", dep.ID,
			"attempt", c.Attempts, "status", rf.Status, "code", rj.code, "wait_ms", decision.Wait.Milliseconds())
		rreq.Failed = append(rreq.Failed, dep.ID)
		if !sleep(ctx, decision.Wait) {
			c.canceled = true
			return true
		}
	}
}

// routerFailure is the router's view of a failed attempt. A failure after the
// provider answered 2xx (an error event, a body that is not the expected
// answer) is a server-side failure of the deployment, 502: its 2xx status is
// not a non-retryable client error that cools the deployment down at once.
func routerFailure(pe *adapter.ProviderError, timedOut bool) router.Failure {
	f := router.Failure{Status: pe.Status}
	switch {
	case timedOut:
		f.Status = http.StatusRequestTimeout
	case pe.Status == 0:
		f.Status, f.Connection = http.StatusInternalServerError, true
	case pe.Status >= 200 && pe.Status < 300:
		f.Status = http.StatusBadGateway
	}
	if pe.RetryAfter > 0 {
		seconds := pe.RetryAfter / time.Second
		if pe.RetryAfter%time.Second != 0 {
			seconds++
		}
		f.RetryAfter = strconv.FormatInt(int64(seconds), 10)
	}
	return f
}

// upstreamOutcome labels a failed attempt for the upstream metrics.
func upstreamOutcome(pe *adapter.ProviderError, timedOut bool) metrics.UpstreamOutcome {
	switch {
	case timedOut:
		return metrics.UpstreamTimeout
	case pe.Status == http.StatusTooManyRequests:
		return metrics.UpstreamRateLimited
	}
	return metrics.UpstreamError
}

// admit runs what must happen before the first provider call: once per
// request, the budget and rate-limit admission.
func (c *Call) admit(ctx context.Context, dep *settings.Deployment) *Rejection {
	return c.admitLimits(ctx)
}

// admitLimits runs the budget and rate-limit admission once per request.
func (c *Call) admitLimits(ctx context.Context) *Rejection {
	if c.admission != nil {
		return nil
	}
	hold, unpriced := c.estimateHold(c.auth.Budgeted())
	if unpriced != "" {
		return InvalidInput("model " + c.Group + " has no price (deployment " + unpriced + "), so a request under a budget cannot be charged")
	}
	adm, err := c.auth.Limit(ctx, hold)
	if err != nil {
		var d *authz.Denial
		if !errors.As(err, &d) {
			c.H.Log.Error("limit failed", "request_id", c.ID, "err", err)
			return internalError()
		}
		if d.Cause != nil {
			c.H.Log.Warn("limit store unavailable", "request_id", c.ID, "err", d.Cause)
		}
		return fromDenial(d)
	}
	c.admission = adm
	return nil
}

// deliver sends one accepted provider response to the client.
func (c *Call) deliver(ctx context.Context, pt *phaseTimer, resp adapter.Response) {
	rc := http.NewResponseController(c.w)
	if !c.Stream {
		c.deliverJSON(ctx, pt, rc, resp)
		return
	}
	c.deliverStream(ctx, pt, rc, resp)
}

func (c *Call) deliverJSON(ctx context.Context, pt *phaseTimer, rc *http.ResponseController, resp adapter.Response) {
	body, err := resp.JSON()
	c.Usage = resp.Usage()
	if err != nil {
		c.responseFailed(ctx, pt, err)
		return
	}
	// The provider has completed its work. A downstream write failure must
	// not discard the observed usage and accounting outcome.
	c.ok = true
	c.price()
	c.endAttempt()
	hdr := c.w.Header()
	hdr.Set("Content-Type", "application/json")
	hdr.Set("Content-Length", strconv.Itoa(len(body)))
	c.commit(resp)
	if err := c.write(rc, body); err != nil {
		c.clientWriteFailed = true
	}
}

func (c *Call) deliverStream(ctx context.Context, pt *phaseTimer, rc *http.ResponseController, resp adapter.Response) {
	for {
		ev, err := resp.Next()
		pt.Restart()
		if !ev.Empty() {
			if werr := c.sendEvent(rc, resp, ev); werr != nil {
				c.Usage = resp.Usage()
				c.canceled = true
				return
			}
		}
		if err == nil {
			continue
		}
		c.Usage = resp.Usage()
		switch {
		case errors.Is(err, io.EOF):
			c.ok = true
			c.price()
			if !c.committed {
				c.w.Header().Set("Content-Type", "text/event-stream")
				c.streaming = true
				c.commit(resp)
			}
		case ctx.Err() != nil:
			c.canceled = true
		case !c.committed:
			c.responseFailed(ctx, pt, err)
		default:
			c.streamFailed(rc, pt, err)
		}
		return
	}
}

// sendEvent writes one event to the client. The first event commits the
// response headers.
func (c *Call) sendEvent(rc *http.ResponseController, resp adapter.Response, ev stream.Event) error {
	if !c.committed {
		c.firstToken = time.Now()
		metrics.TTFB(c.Dep.ID, c.firstToken.Sub(c.attemptStart))
		c.w.Header().Set("Content-Type", "text/event-stream")
		c.streaming = true
		c.commit(resp)
	}
	return c.writeEvent(rc, ev)
}

// providerFailure maps an error from a response that was already accepted to
// the rejection the client sees.
func (c *Call) providerFailure(pt *phaseTimer, err error) *Rejection {
	if pt.Expired() {
		return Reject(http.StatusGatewayTimeout, adapter.CodeUpstreamTimeout, "", "upstream response timed out")
	}
	if pe, ok := adapter.AsProviderError(err); ok && !pe.Canceled() {
		return fromProvider(pe)
	}
	return Reject(http.StatusBadGateway, adapter.CodeUpstreamError, "", "upstream response failed")
}

// responseFailed answers a response that failed before anything was sent: a
// JSON body that could not be read, or a stream that failed before its first
// event.
func (c *Call) responseFailed(ctx context.Context, pt *phaseTimer, err error) {
	if ctx.Err() != nil {
		c.canceled = true
		return
	}
	c.H.Log.Warn("provider response failed", "request_id", c.ID, "deployment", c.Dep.ID, "err", err)
	c.fail(c.providerFailure(pt, err))
}

// streamFailed ends a stream that failed after the response started with one
// error event in the error format of the route.
func (c *Call) streamFailed(rc *http.ResponseController, pt *phaseTimer, err error) {
	c.H.Log.Warn("provider stream failed", "request_id", c.ID, "deployment", c.Dep.ID, "err", err)
	rj := c.providerFailure(pt, err)
	c.rj = rj
	c.rejectReason = rj.message
	if c.Usage.Known {
		c.price()
	}
	ev := c.API.ErrorEvent(rj)
	if werr := c.writeEvent(rc, ev); werr != nil {
		c.canceled = true
	}
}

// commit writes the response headers with status 200. Every later failure
// ends the stream instead of sending an error body.
func (c *Call) commit(resp adapter.Response) {
	hdr := c.w.Header()
	for k, vs := range adapter.UpstreamHeaders(resp.Header()) {
		hdr[k] = vs
	}
	c.setHeaders(hdr)
	c.committed = true
	c.w.WriteHeader(http.StatusOK)
}

func (c *Call) writeEvent(rc *http.ResponseController, ev stream.Event) error {
	c.setWriteDeadline(rc)
	if err := sse.WriteEvent(c.w, ev); err != nil {
		return err
	}
	return flush(rc)
}

func (c *Call) write(rc *http.ResponseController, b []byte) error {
	c.setWriteDeadline(rc)
	if _, err := c.w.Write(b); err != nil {
		return err
	}
	return flush(rc)
}

func (c *Call) setWriteDeadline(rc *http.ResponseController) {
	if c.H.WriteTimeout > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(c.H.WriteTimeout))
	}
}

func flush(rc *http.ResponseController) error {
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

// fail records rj as the request's failure and, while nothing has been sent,
// answers the client with it.
func (c *Call) fail(rj *Rejection) {
	c.rj = rj
	c.rejectReason, c.quiet = rj.reason, rj.quiet
	if c.rejectReason == "" {
		c.rejectReason = rj.message
	}
	if c.committed {
		return
	}
	c.committed = true
	hdr := c.w.Header()
	for k, v := range rj.header {
		hdr.Set(k, v)
	}
	c.setHeaders(hdr)
	status, body := c.errorBody(rj)
	writeBody(c.w, status, body)
}

// endAttempt closes the running attempt's upstream time. It does nothing
// when no attempt runs.
func (c *Call) endAttempt() {
	if !c.attemptStart.IsZero() {
		c.lastAttempt = time.Since(c.attemptStart)
		c.upstreamDone += c.lastAttempt
		c.attemptStart = time.Time{}
	}
}

// overheadBefore is the gateway time so far: the elapsed time minus the time
// spent in provider attempts, including the running one.
func (c *Call) overheadBefore() time.Duration {
	upstream := c.upstreamDone
	if !c.attemptStart.IsZero() {
		upstream += time.Since(c.attemptStart)
	}
	return time.Since(c.Start) - upstream
}

// sleep waits d or until ctx ends; it reports whether d passed.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// newUUID returns a random version 4 UUID, the request id form.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func peerIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// readSession sets the client conversation marker the adapters project into
// provider headers.
func (c *Call) readSession() {
	c.sessionID = sessionid.Extract(c.R.Header, c.Obj)
}
