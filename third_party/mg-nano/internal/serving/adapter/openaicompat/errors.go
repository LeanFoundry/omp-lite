package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
)

// maxMessageBytes bounds the provider text a client error message carries.
const maxMessageBytes = 2048

// StatusError builds the ProviderError for a provider answer with a non-2xx
// status. text is the provider body (possibly cut at the read limit).
//
// The client status is the provider's status, except that 422 becomes 400 and
// a status outside 400-599 becomes 502. The message is the provider's own
// error message (error.message or message of a JSON body, else the body
// text); it holds no credentials because providers do not echo them.
func StatusError(provider string, status int, text []byte, h http.Header) *adapter.ProviderError {
	client := status
	switch {
	case status == http.StatusUnprocessableEntity:
		client = http.StatusBadRequest
	case status < 400 || status > 599:
		client = http.StatusBadGateway
	}
	message := providerMessage(text)
	if message == "" {
		message = provider + " returned status " + strconv.Itoa(status)
	}
	return &adapter.ProviderError{
		Status:       status,
		ClientStatus: client,
		Code:         adapter.CodeUpstreamError,
		Type:         adapter.OpenAIErrorType(client),
		Message:      message,
		RetryAfter:   providerRetryAfter(status, h, text, time.Now()),
		NoRetry:      strings.EqualFold(strings.TrimSpace(h.Get("X-Should-Retry")), "false"),
		Err:          fmt.Errorf("provider status %d: %s", status, truncate(string(text), 512)),
	}
}

// providerMessage extracts the message of a provider error body.
func providerMessage(text []byte) string {
	text = bytes.TrimSpace(text)
	if len(text) == 0 {
		return ""
	}
	if obj, ok := Members(text); ok {
		if raw, ok := obj.Get("error"); ok {
			if s, ok := String(raw); ok && s != "" {
				return cutMessage(s)
			}
			if inner, ok := Members(raw); ok {
				if s, ok := String(mustGet(inner, "message")); ok && s != "" {
					return cutMessage(s)
				}
			}
		}
		if s, ok := String(mustGet(obj, "message")); ok && s != "" {
			return cutMessage(s)
		}
	}
	return cutMessage(string(text))
}

func mustGet(o Object, key string) json.RawMessage {
	raw, _ := o.Get(key)
	return raw
}

// cutMessage bounds s to maxMessageBytes without splitting a rune.
func cutMessage(s string) string {
	if len(s) <= maxMessageBytes {
		return s
	}
	cut := maxMessageBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// TransportError builds the ProviderError for an exchange that produced no
// response. maybeSent reports whether the request may have reached the
// provider; timeout is the attempt's limit for the message, 0 when unknown.
//
// A deadline or network timeout answers 504 upstream_timeout, a canceled
// context has no client answer, and any other failure answers 502
// upstream_connection. The client message never names the deployment's host,
// address or URL, which can hold a key in its query; Err keeps the cause
// without the URL for logs.
func TransportError(ctx context.Context, err error, maybeSent bool, timeout time.Duration) *adapter.ProviderError {
	cause := err
	var ue *url.Error
	if errors.As(err, &ue) {
		cause = ue.Err
	}
	pe := &adapter.ProviderError{MaybeSent: maybeSent, Err: cause}
	var ne net.Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		msg := "upstream request timed out"
		if timeout > 0 {
			msg += " after " + timeout.String()
		}
		pe.ClientStatus, pe.Code, pe.Message = http.StatusGatewayTimeout, adapter.CodeUpstreamTimeout, msg
		pe.Type = adapter.OpenAIErrorType(pe.ClientStatus)
	case ctx.Err() != nil:
		// The client canceled the request.
	default:
		pe.ClientStatus, pe.Code, pe.Message = http.StatusBadGateway, adapter.CodeUpstreamConnection, "upstream connection failed"
		pe.Type = adapter.OpenAIErrorType(pe.ClientStatus)
	}
	return pe
}

// RequestError reports invalid client input detected before provider contact:
// 400 invalid_request.
func RequestError(message string) *adapter.ProviderError {
	return &adapter.ProviderError{
		ClientInput:  true,
		ClientStatus: http.StatusBadRequest,
		Code:         adapter.CodeInvalidRequest,
		Type:         adapter.OpenAIErrorType(http.StatusBadRequest),
		Message:      message,
		Err:          errors.New(truncate(message, 512)),
	}
}

// ParamError is RequestError for a request parameter the provider cannot
// take: 400 unsupported_parameter, with the parameter named.
func ParamError(param, message string) *adapter.ProviderError {
	pe := RequestError(message)
	pe.Code, pe.Param = "unsupported_parameter", param
	return pe
}

// MidStreamError is the error for a provider stream that delivers an error
// event after the response started: 502 upstream_error. The request may have
// been billed, so MaybeSent is set.
func MidStreamError(message string) *adapter.ProviderError {
	if message == "" {
		message = "upstream stream failed"
	}
	return &adapter.ProviderError{
		Status:       http.StatusOK,
		ClientStatus: http.StatusBadGateway,
		Code:         adapter.CodeUpstreamError,
		Type:         adapter.OpenAIErrorType(http.StatusBadGateway),
		Message:      cutMessage(message),
		MaybeSent:    true,
		Err:          errors.New(truncate(message, 512)),
	}
}

// StreamReadTimeout is the error for a provider stream that stalls past the
// read timeout: 504 upstream_timeout.
func StreamReadTimeout() *adapter.ProviderError {
	const message = "upstream stream timed out"
	return &adapter.ProviderError{
		ClientStatus: http.StatusGatewayTimeout,
		Code:         adapter.CodeUpstreamTimeout,
		Type:         adapter.OpenAIErrorType(http.StatusGatewayTimeout),
		Message:      message,
		MaybeSent:    true,
		Err:          errors.New(message),
	}
}

// RetryAfter parses delta seconds or an HTTP date and returns 0 for missing,
// invalid or expired values. It retains fractional date delays so routing
// can round up without making a deployment eligible before its reset.
func RetryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil {
		if n <= 0 || uint64(n) > uint64((1<<63-1)/int64(time.Second)) {
			return 0
		}
		return time.Duration(n) * time.Second
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return 0
	}
	d := t.Sub(now)
	if d <= 0 {
		return 0
	}
	return d
}

// providerRetryAfter reads the retry delay of a provider answer: Retry-After,
// and for a 429 the Codex reset signals (a usage_limit_reached body with
// resets_at, and the rate-limit window headers at 100 percent used).
func providerRetryAfter(status int, h http.Header, text []byte, now time.Time) time.Duration {
	retryAfter := RetryAfter(h, now)
	if status != http.StatusTooManyRequests {
		return retryAfter
	}
	if retryAfter < 0 {
		retryAfter = 0
	}
	var body struct {
		Error struct {
			Type     string          `json:"type"`
			ResetsAt json.RawMessage `json:"resets_at"`
		} `json:"error"`
	}
	if json.Unmarshal(text, &body) == nil && body.Error.Type == "usage_limit_reached" {
		if d := resetRetryAfter(strings.TrimSpace(string(body.Error.ResetsAt)), now); d > retryAfter {
			retryAfter = d
		}
	}

	// Codex's active metered limit selects the header family; an absent limit
	// uses the legacy family. Window minutes are optional metadata, not a reset.
	limit := strings.ToLower(strings.TrimSpace(h.Get("X-Codex-Active-Limit")))
	if limit == "" {
		limit = "codex"
	}
	prefix := "X-" + strings.ReplaceAll(limit, "_", "-")
	for _, window := range []string{"primary", "secondary"} {
		used, err := strconv.ParseFloat(strings.TrimSpace(h.Get(prefix+"-"+window+"-used-percent")), 64)
		if err != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 100 {
			continue
		}
		if d := resetRetryAfter(strings.TrimSpace(h.Get(prefix+"-"+window+"-reset-at")), now); d > retryAfter {
			retryAfter = d
		}
	}
	return retryAfter
}

// resetRetryAfter parses a Unix-second reset without overflowing Duration.
func resetRetryAfter(value string, now time.Time) time.Duration {
	reset, err := strconv.ParseInt(value, 10, 64)
	if err != nil || reset <= 0 || reset <= now.Unix() {
		return 0
	}
	const maxDuration = time.Duration(1<<63 - 1)
	latest := now.Add(maxDuration)
	if reset > latest.Unix() {
		return 0
	}
	return time.Unix(reset, 0).Sub(now)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
