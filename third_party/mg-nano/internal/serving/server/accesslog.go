package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// accessUserAgentLimit caps the user agent an access line carries.
const accessUserAgentLimit = 200

// accessMessageLimit caps the error message an access line carries; provider
// errors can hold whole request echoes.
const accessMessageLimit = 300

// statusWriter records the status the client received.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(status int) {
	if s.status == 0 && status >= 200 {
		s.status = status
	}
	s.ResponseWriter.WriteHeader(status)
}

func (s *statusWriter) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the real writer for Flush and
// write deadlines.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// userAgentAttr is the request's user agent cut to accessUserAgentLimit
// bytes at a character boundary.
func userAgentAttr(r *http.Request) slog.Attr {
	ua := r.UserAgent()
	if len(ua) > accessUserAgentLimit {
		cut := accessUserAgentLimit
		for cut > 0 && !utf8.RuneStart(ua[cut]) {
			cut--
		}
		ua = ua[:cut]
	}
	return slog.String("user_agent", ua)
}

// logAccess writes the one "request completed" line of a request. It runs
// after finish, so usage and cost are final.
//
// Level: debug for overload rejections (they can arrive many per second and
// show in the metrics), error for 5xx, warn for 4xx and for a stream the
// provider broke after it started, info otherwise. A client that went away
// is info: nothing failed on serving's side.
func (c *Call) logAccess(status int) {
	level := slog.LevelInfo
	switch {
	case c.quiet:
		level = slog.LevelDebug
	case status >= 500:
		level = slog.LevelError
	case status >= 400, c.rj != nil:
		level = slog.LevelWarn
	}
	log := c.H.Log
	ctx := context.WithoutCancel(c.R.Context())
	if log == nil || !log.Enabled(ctx, level) {
		return
	}
	end := time.Now()
	attrs := make([]slog.Attr, 0, 24)
	attrs = append(attrs,
		slog.String("request_id", c.ID),
		slog.String("method", c.R.Method),
		slog.String("path", c.R.URL.Path),
		slog.Int("status", status),
	)
	if c.Model != "" {
		attrs = append(attrs, slog.String("model", c.Model))
	}
	if c.Dep != nil {
		attrs = append(attrs, slog.String("deployment", c.Dep.ID), slog.String("upstream", c.Dep.Provider+"/"+c.Dep.Model))
	}
	if effort := requestEffort(c.Obj); effort != "" {
		attrs = append(attrs, slog.String("effort", effort))
	}
	if c.Obj != nil {
		attrs = append(attrs, slog.Bool("stream", c.Stream))
	}
	if name := c.Principal.KeyName; name != "" {
		attrs = append(attrs, slog.String("key_name", name))
	}
	if team := c.Principal.TeamName; team != "" {
		attrs = append(attrs, slog.String("team", team))
	}
	if project := c.Principal.ProjectName; project != "" {
		attrs = append(attrs, slog.String("project", project))
	}
	if c.clientIP != "" {
		attrs = append(attrs, slog.String("client_ip", c.clientIP))
	}
	attrs = append(attrs, userAgentAttr(c.R))
	if c.Attempts > 1 {
		attrs = append(attrs, slog.Int("attempts", c.Attempts))
	}

	switch {
	case c.rejectReason != "":
		attrs = append(attrs, slog.String("reason", c.rejectReason))
		if c.rj != nil {
			attrs = append(attrs, slog.String("error", c.rj.code))
		}
	case c.canceled:
		attrs = append(attrs, slog.String("reason", "client went away"))
	}
	if c.rj != nil && c.Dep != nil && c.rj.message != "" && c.rejectReason == c.rj.message {
		// A provider message can be long: it is cut.
		msg := c.rj.message
		if len(msg) > accessMessageLimit {
			msg = msg[:accessMessageLimit] + "…"
		}
		attrs = append(attrs, slog.String("message", msg))
	}

	if u := c.Usage; u.Known {
		attrs = append(attrs,
			slog.Int64("in", u.Input),
			slog.Int64("in_cache_read", u.CacheRead),
			slog.Int64("in_cache_write", u.CacheWrite5m+u.CacheWrite1h),
			slog.Int64("out", u.Output+u.Reasoning),
			slog.Int64("total", u.Total()),
		)
		// A client that left after the provider reported usage is still
		// billed, so a non-zero cost is logged for it too.
		if c.ok || c.cost > 0 {
			attrs = append(attrs, slog.String("cost", formatCost(c.cost)))
		}
	}
	attrs = append(attrs, slog.Int64("duration_ms", end.Sub(c.Start).Milliseconds()))
	if c.Stream && !c.firstToken.IsZero() {
		attrs = append(attrs, slog.Int64("ttft_ms", c.firstToken.Sub(c.Start).Milliseconds()))
	}
	if tps, ok := c.tokensPerSecond(end); ok {
		attrs = append(attrs, slog.String("tps", strconv.FormatFloat(tps, 'f', 1, 64)))
	}
	log.LogAttrs(ctx, level, "request completed", attrs...)
}

// minGeneration is the shortest generation window tokensPerSecond divides
// by. A stream that arrives in one burst has no meaningful rate.
const minGeneration = 50 * time.Millisecond

// tokensPerSecond is the output token rate of the provider's generation.
// For a stream it is output tokens over the time from the first event to the
// end, so queueing and prompt processing do not dilute it. A JSON response
// arrives in one piece, so its rate covers the whole provider call. A client
// that left mid-stream is billed for the tokens seen so far, so its rate over
// the part it received counts too.
func (c *Call) tokensPerSecond(end time.Time) (float64, bool) {
	partial := (c.canceled || c.rj != nil) && c.streaming
	out := c.Usage.Output + c.Usage.Reasoning
	if !(c.ok || partial) || !c.Usage.Known || out <= 0 {
		return 0, false
	}
	from := c.callStart
	if c.Stream {
		from = c.firstToken
	}
	if from.IsZero() {
		return 0, false
	}
	d := end.Sub(from)
	if d < minGeneration {
		return 0, false
	}
	return float64(out) / d.Seconds(), true
}

// requestEffort is the reasoning effort the client asked for, in the field
// its API uses: Chat Completions reasoning_effort, Responses reasoning.effort,
// Messages output_config.effort, or Messages thinking (adaptive, or the
// budget of enabled thinking). "" when the request names none.
func requestEffort(obj map[string]any) string {
	if s, ok := obj["reasoning_effort"].(string); ok && s != "" {
		return s
	}
	if r, ok := obj["reasoning"].(map[string]any); ok {
		if s, ok := r["effort"].(string); ok && s != "" {
			return s
		}
	}
	if oc, ok := obj["output_config"].(map[string]any); ok {
		if s, ok := oc["effort"].(string); ok && s != "" {
			return s
		}
	}
	if t, ok := obj["thinking"].(map[string]any); ok {
		switch t["type"] {
		case "adaptive":
			return "adaptive"
		case "enabled":
			if b, ok := t["budget_tokens"].(json.Number); ok {
				return "budget:" + b.String()
			}
			return "enabled"
		}
	}
	return ""
}

// formatCost prints a dollar amount with up to 8 decimals and no trailing zeros.
func formatCost(v float64) string {
	s := strconv.FormatFloat(v, 'f', 8, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}
