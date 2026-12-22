// Package adapter defines how the request handler hands one provider attempt
// to a protocol adapter. The adapters live under inference/messages,
// inference/chat and inference/responses.
//
// The handler owns the client connection, retries, cleanup and accounting.
// An adapter only converts: it builds the provider request, sends it through
// the shared HTTP client, checks the provider status and headers, and turns
// the provider response into output in the inbound API's format
// (Request.API) and observed usage. It never writes to the client and never
// decides on retries.
package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// Inbound APIs, the values of Request.API. The server registers adapter
// families per (API, family name), so an adapter only receives requests
// of the APIs it was registered for.
const (
	// APIMessages is POST /v1/messages (Anthropic Messages).
	APIMessages = "messages"
	// APIChatCompletions is POST /v1/chat/completions (OpenAI Chat
	// Completions) and its alias /chat/completions.
	APIChatCompletions = "chat_completions"
	// APIResponses is POST /v1/responses (OpenAI Responses) and its alias
	// /responses.
	APIResponses = "responses"
)

// Request is the client's request after admission.
type Request struct {
	// API names the inbound API the client called (APIMessages, ...). An
	// adapter registered for one API only may ignore it; one registered
	// for several switches on it.
	API string
	// Body is the client's body as received: one JSON object. The handler has
	// already checked its size and parsed it. Adapters must not modify it;
	// they build their own provider body from it.
	Body []byte
	// ContentType is the media type of Body: "application/json".
	ContentType string
	// Model is the public model name: the body's "model" field.
	Model string
	// Stream is true when the body's "stream" field is true.
	Stream bool
	// Header holds the client's request headers. Adapters forward only the
	// headers they are allowed to forward, never credentials.
	Header http.Header
	// SessionID is the selected client conversation marker from the original
	// request. Adapters project it into missing upstream session headers.
	// Empty means no usable marker; never invent one or re-extract after translation.
	SessionID string
}

// Attempt is one provider call granted to an adapter.
type Attempt struct {
	// ID identifies the attempt in logs and accounting.
	ID string
	// Deployment is the deployment the router chose, from the settings
	// version the request was admitted with.
	Deployment *settings.Deployment
	Request    *Request
	// Timeout is the time the router granted the attempt; adapters report it
	// in timeout messages. Zero means no limit.
	Timeout time.Duration
}

// Adapter converts one attempt.
type Adapter interface {
	// Start sends the provider request and returns once the provider status
	// and headers have been accepted. A provider failure before that point is
	// returned as a *ProviderError. Start must honor ctx: cancellation stops
	// the provider call.
	Start(ctx context.Context, client *http.Client, a *Attempt) (Response, error)
}

// Response is an accepted provider response for one attempt. The handler
// calls exactly one of Next (streaming requests) or JSON (non-streaming
// requests), then always calls Close.
type Response interface {
	// Header returns the headers for the client response, such as
	// Content-Type and the request-id headers the adapter may pass on.
	Header() http.Header
	// Next returns the next client event for a streaming request, in the
	// inbound API's framing (named Messages events, or data-only events
	// such as Chat Completions chunks and a final [DONE]). It returns
	// io.EOF after the last event (message_stop for Messages) has been
	// returned. Any other error is a protocol failure, an early end of the
	// provider stream, or cancellation; the handler then ends the client
	// stream without inventing closing events.
	Next() (stream.Event, error)
	// JSON returns the complete response body, in the inbound API's
	// format, for a non-streaming request.
	JSON() ([]byte, error)
	// Usage returns the usage observed so far. It is valid after Next or
	// JSON returned, including after an error.
	Usage() stream.Usage
	// ProviderRequestID returns the provider's request or response id, or
	// "" when the provider sent none.
	ProviderRequestID() string
	// Close releases the provider response. It is safe to call more than
	// once.
	Close() error
}

// Error codes of provider failures; they are the machine codes the client
// error body and the call log carry.
const (
	CodeInvalidRequest     = "invalid_request"
	CodeUpstreamError      = "upstream_error"
	CodeUpstreamTimeout    = "upstream_timeout"
	CodeUpstreamConnection = "upstream_connection"
)

// ProviderError reports an attempt that failed before Start returned a
// Response, or a stream that failed after it.
type ProviderError struct {
	// Status is the provider's HTTP status, or 0 when no response arrived
	// (connection failure, timeout, cancellation).
	Status int
	// ClientStatus is the HTTP status the client receives. 0 means the client
	// canceled the request and nobody receives an answer.
	ClientStatus int
	// Code is the machine code (CodeUpstreamError, ...).
	Code string
	// Type is the OpenAI error type of the client error body.
	Type string
	// Param is the request parameter the error names, "" when none.
	Param string
	// Message is the client-visible message. It carries the provider's own
	// message text but never credentials or the deployment's address.
	Message string
	// ClientInput marks invalid client input detected before provider contact.
	ClientInput bool
	// RetryAfter is the provider's retry delay or remaining quota-reset time,
	// normalized for internal routing only. Zero means no usable timing.
	RetryAfter time.Duration
	// NoRetry is true when the provider said a retry cannot succeed
	// (x-should-retry: false).
	NoRetry bool
	// MaybeSent is true when the request may have reached the provider, so
	// the outcome (and any paid work) is unknown.
	MaybeSent bool
	// Err is the underlying cause, for logs. It may hold provider text but
	// never credentials.
	Err error
}

func (e *ProviderError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("provider status %d: %v", e.Status, e.Err)
	}
	return fmt.Sprintf("provider call failed: %v", e.Err)
}

func (e *ProviderError) Unwrap() error { return e.Err }

// Canceled reports whether the client canceled the request, so no error body
// is sent.
func (e *ProviderError) Canceled() bool { return e.ClientStatus == 0 }

// OpenAIBody renders the OpenAI error object
// {"error":{"message","type","param","code"}}. It is nil when the client
// canceled the request.
func (e *ProviderError) OpenAIBody() []byte {
	if e.Canceled() {
		return nil
	}
	var param any
	if e.Param != "" {
		param = e.Param
	}
	return marshal(map[string]any{"error": struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Param   any    `json:"param"`
		Code    string `json:"code"`
	}{e.Message, e.Type, param, e.Code}})
}

// OpenAIErrorType returns the OpenAI error type for a client status.
func OpenAIErrorType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "api_error"
	}
	return "invalid_request_error"
}

func marshal(v any) []byte {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(fmt.Sprintf("adapter: cannot encode %T: %v", v, err))
	}
	return []byte(strings.TrimSuffix(sb.String(), "\n"))
}

// AsProviderError returns err as a *ProviderError when it is one.
func AsProviderError(err error) (*ProviderError, bool) {
	var pe *ProviderError
	ok := errors.As(err, &pe)
	return pe, ok
}
