package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/authz"
	"github.com/LeanFoundry/mg-nano/internal/serving/router"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// Machine codes serving itself raises. Authorization, routing and adapter
// codes come from their packages.
const (
	CodeInvalidRequest       = adapter.CodeInvalidRequest
	CodeUnsupportedParameter = "unsupported_parameter"
	CodeServiceUnavailable   = authz.CodeServiceUnavailable
	CodeInternalError        = "internal_error"
)

// Rejection is an answer serving gives instead of a provider response. The
// API of the route renders it (API.ErrorBody): the machine code is the OpenAI
// error code and the call log error_code.
type Rejection struct {
	status  int
	code    string
	param   string
	message string
	// denial and provider are the authorization denial or provider error the
	// rejection came from. The OpenAI and Anthropic renderers send their
	// own bodies, which carry the original error type; an API with another
	// error format renders from status, code, param and message.
	denial   *authz.Denial
	provider *adapter.ProviderError
	header   map[string]string
	// reason is logged, never sent. It defaults to the message.
	reason string
	// quiet logs at debug level: overload can reject many requests per
	// second, and the overload itself shows in the metrics.
	quiet bool
}

// Reject is a rejection with a status, a machine code, the request field it
// is about (param, "" for none) and the client-facing message.
func Reject(status int, code, param, message string) *Rejection {
	return &Rejection{status: status, code: code, param: param, message: message}
}

// InvalidInput rejects malformed client input: 400 invalid_request.
func InvalidInput(message string) *Rejection {
	return Reject(http.StatusBadRequest, CodeInvalidRequest, "", message)
}

// InvalidParam rejects a request whose field param is invalid.
func InvalidParam(param, message string) *Rejection {
	return Reject(http.StatusBadRequest, CodeInvalidRequest, param, message)
}

// Unsupported rejects a request that uses something serving does not
// implement: 400 unsupported_parameter naming param.
func Unsupported(param, message string) *Rejection {
	return Reject(http.StatusBadRequest, CodeUnsupportedParameter, param, message)
}

// Unavailable is serving's 503 for a condition that should clear on its own.
func Unavailable(reason string) *Rejection {
	rj := Reject(http.StatusServiceUnavailable, CodeServiceUnavailable, "",
		"modelgateway is temporarily unavailable: "+reason)
	rj.header = map[string]string{"Retry-After": "1"}
	rj.reason = reason
	return rj
}

// overloaded is unavailable for a full entry limit.
func overloaded(reason string) *Rejection {
	rj := Unavailable(reason)
	rj.quiet = true
	return rj
}

// fromDenial turns an authorization denial into a rejection.
func fromDenial(d *authz.Denial) *Rejection {
	rj := &Rejection{status: d.Status, code: d.Code, param: d.Param, message: d.Message, denial: d}
	if len(d.Headers) > 0 {
		rj.header = d.Headers
	}
	return rj
}

// fromRouter turns a routing failure into a rejection.
func fromRouter(e *router.Error) *Rejection {
	rj := Reject(e.Status, e.Code, "", e.Message)
	if e.RetryAfter > 0 {
		rj.header = retryAfterHeader(e.RetryAfter)
	}
	return rj
}

// fromProvider turns a provider error into the rejection the client sees,
// with the provider's retry delay as Retry-After: the embedded gateway's only
// client is omp-lite in process, which waits it out instead of retrying at once.
// X-Should-Retry: false passes through, so the client does not retry at all.
func fromProvider(pe *adapter.ProviderError) *Rejection {
	rj := &Rejection{status: pe.ClientStatus, code: pe.Code, param: pe.Param, message: pe.Message, provider: pe}
	if pe.RetryAfter > 0 {
		rj.header = retryAfterHeader(pe.RetryAfter)
	}
	if pe.NoRetry {
		if rj.header == nil {
			rj.header = map[string]string{}
		}
		rj.header["X-Should-Retry"] = "false"
	}
	return rj
}

// retryAfterHeader is a Retry-After of d in whole seconds, rounded up.
func retryAfterHeader(d time.Duration) map[string]string {
	return map[string]string{"Retry-After": strconv.FormatInt(int64((d+time.Second-1)/time.Second), 10)}
}

// OpenAIErrorBody renders r as {"error":{"message","type","param","code"}},
// the error body of the OpenAI APIs, with the status of the rejection. A
// denial or provider error keeps the error type of its own package.
func OpenAIErrorBody(r *Rejection) (status int, body []byte) {
	switch {
	case r.denial != nil:
		return r.status, r.denial.Body()
	case r.provider != nil:
		if b := r.provider.OpenAIBody(); b != nil {
			return r.status, b
		}
	}
	return r.status, openAIBody(r)
}

// OpenAIErrorEvent is the stream event that ends a Chat Completions stream
// that failed after the first byte was sent. Chat Completions has no named
// events: the error is a data-only chunk, and no [DONE] follows.
func OpenAIErrorEvent(r *Rejection) stream.Event {
	return stream.Event{Data: openAIBody(r), DataOnly: true}
}

func openAIBody(r *Rejection) []byte {
	var prm any
	if r.param != "" {
		prm = r.param
	}
	return marshal(map[string]any{"error": map[string]any{
		"message": r.message, "type": adapter.OpenAIErrorType(r.status), "param": prm, "code": r.code}})
}

func marshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		// Only strings and nil are marshalled.
		panic(err)
	}
	return b
}
