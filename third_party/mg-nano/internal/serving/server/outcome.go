package server

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/accounting"
	"github.com/LeanFoundry/mg-nano/internal/serving/metrics"
)

// finishTimeout bounds the Valkey and accounting work after the response.
// It runs even when the client is gone.
const finishTimeout = 5 * time.Second

// statusClientClosed is the status recorded for a request whose client left
// before any response was written. Nothing is sent.
const statusClientClosed = 499

// finish settles the request once: the accounting outcome, the limiter
// counters and the request metrics. It runs after the last byte was written.
func (c *Call) finish() {
	h := c.H
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.R.Context()), finishTimeout)
	defer cancel()
	end := time.Now()

	o, charged := c.outcome(end)
	if o != nil && c.reservation != nil {
		if err := h.Writer.Handoff(c.reservation, o); err != nil {
			h.Log.Warn("accounting handoff failed", "request_id", c.ID, "err", err)
			c.reservation.Release()
		}
		c.reservation = nil
	}
	if c.reservation != nil {
		c.reservation.Release()
		c.reservation = nil
	}
	if c.admission != nil {
		// A canceled call still gives its budget hold and max_parallel slot
		// back; tokens and cost are counted only when the call is charged.
		tokens, cost := int64(0), 0.0
		if charged {
			tokens, cost = c.Usage.Total(), c.cost
		}
		if err := c.admission.Finish(ctx, charged, tokens, cost); err != nil {
			h.Log.Warn("rate limit finish failed", "request_id", c.ID, "err", err)
		}
	}
	c.observe(end)
}

// outcome builds the accounting outcome of the request, and reports whether
// it is charged (tokens and cost count against the limits). It returns nil
// for a request that has no call log: one whose key is not known, and one
// whose client left before the provider reported any usage.
//
// One rule covers every answer that did not reach its end: a stream that ended
// before its terminal event. Such a call is a success when the provider
// reported usage before it broke, priced on that usage because the provider
// bills it. A stream marks it with StreamIncomplete.
func (c *Call) outcome(end time.Time) (*accounting.Outcome, bool) {
	if !c.authed || c.V == nil {
		return nil, false
	}
	switch {
	case c.ok:
		o := c.baseOutcome(end)
		c.successFields(o)
		o.ClientWriteFailed = c.clientWriteFailed
		return o, true
	case c.Dep != nil && (c.canceled || c.rj != nil) && c.billableWork():
		o := c.baseOutcome(end)
		c.successFields(o)
		o.StreamIncomplete = "provider_error"
		if c.canceled {
			o.StreamIncomplete = "client_disconnect"
		}
		return o, true
	case c.canceled:
		return nil, false
	case c.rj != nil:
		o := c.baseOutcome(end)
		o.Status = accounting.StatusFailure
		o.Error = &accounting.ErrorInfo{Code: c.rj.code, Message: c.rj.message}
		return o, false
	}
	return nil, false
}

// billableWork says whether a call that did not complete has provider work to
// charge: a body whose delivery started with the usage already known.
func (c *Call) billableWork() bool {
	return c.streaming && c.Usage.Known
}

// successFields completes o for completed provider work.
func (c *Call) successFields(o *accounting.Outcome) {
	c.price()
	o.Status = accounting.StatusSuccess
	o.Usage = c.Usage
	o.Request = c.priceRequest()
	o.Price, o.PriceRef, o.MarginPercent, o.FeePercent = c.Dep.Price, c.Dep.PriceRef, c.Dep.MarginPercent, c.Dep.FeePercent
}

// baseOutcome holds the fields every outcome shares.
func (c *Call) baseOutcome(end time.Time) *accounting.Outcome {
	p := c.Principal
	session := c.sessionID
	if session == "" {
		session = newUUID()
	}
	trace := c.R.Header.Get("x-mg-trace-id")
	o := &accounting.Outcome{
		RequestID:      c.ID,
		CallType:       c.route(),
		Endpoint:       c.R.URL.Path,
		Started:        c.Start,
		Ended:          end,
		FirstToken:     c.firstToken,
		APIKey:         p.KeyHash,
		KeyName:        p.KeyName,
		UserID:         p.UserID,
		TeamID:         p.TeamID,
		ProjectID:      p.ProjectID,
		OrganizationID: p.OrgID,
		EndUser:        p.EndUserID,
		SessionID:      session,
		TraceID:        trace,
		ClientIP:       c.clientIP,
		Tags:           c.outcomeTags(),
		RequestedModel: c.RequestedModel,
		Model:          c.Model,
		ModelGroup:     c.modelGroup(),
		Generation:     c.V.Generation,
		Attempts:       c.Attempts,
		Retries:        c.retries(),
		Fallbacks:      c.fallbacks(),
		OverheadMS:     float64(end.Sub(c.Start)-c.upstreamDone) / float64(time.Millisecond),
		Metadata:       c.metadata,
		RequestBody:    c.Obj,
	}
	if o.OverheadMS < 0 {
		o.OverheadMS = 0
	}
	if d := c.Dep; d != nil {
		o.Model = d.Model
		o.DeploymentID = d.ID
		o.Provider = d.Provider
		o.UpstreamBase = d.BaseURL
	}
	return o
}

// outcomeTags are the tags of the call log row, success or failure: the ones the client, the key and the team set, then
// "User-Agent: <product>" (the part before the first slash) and "User-Agent: <full>" of the client. Every tag is listed
// once, and c.tags is not changed.
func (c *Call) outcomeTags() []string {
	tags := slices.Clone(c.tags)
	if ua := strings.TrimSpace(c.R.UserAgent()); ua != "" {
		if product, _, found := strings.Cut(ua, "/"); found && product != "" {
			tags = mergeTags(tags, []string{"User-Agent: " + product})
		}
		tags = mergeTags(tags, []string{"User-Agent: " + ua})
	}
	return tags
}

// priceRequest returns the request fields the image price conditions test:
// the size and quality of an image generation or edit, as sent. Other routes
// have none; their body fields of the same name mean something else.
func (c *Call) priceRequest() accounting.Request {
	if r := c.route(); r != accounting.CallTypeImageGeneration && r != accounting.CallTypeImageEdit {
		return accounting.Request{}
	}
	size, _ := c.Obj["size"].(string)
	quality, _ := c.Obj["quality"].(string)
	return accounting.Request{Size: size, Quality: quality}
}

// price computes the cost of the usage observed so far.
func (c *Call) price() {
	if c.Dep == nil || !c.Usage.Known {
		return
	}
	p := accounting.Price(c.Dep.Price, c.Dep.PriceRef, c.Usage, c.Start, c.priceRequest(), c.Dep.MarginPercent, c.Dep.FeePercent)
	c.cost, c.listCost, c.margin, c.marginPercent = p.Cost, p.ListCost, p.Margin, p.MarginPercent
	c.priced = true
}

// observe records the request metrics.
func (c *Call) observe(end time.Time) {
	status := c.sw.status
	if status == 0 {
		status = statusClientClosed
	}
	code := ""
	switch {
	case c.rj != nil:
		code = c.rj.code
	case c.canceled:
		code = "client_disconnect"
	}
	group := c.Group
	if group == "" {
		group = c.Model
	}
	metrics.Request(c.route(), group, metrics.StatusClass(status), code, end.Sub(c.Start))
	metrics.Overhead(c.route(), max(end.Sub(c.Start)-c.upstreamDone, 0))
}
