package viamessages

import (
	"encoding/json"
	"fmt"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
)

// providerName is the provider id the adapter serves.
const providerName = "anthropic"

// unsupported is the client error for a request member the translation to
// Messages cannot express: 400 unsupported_parameter naming param.
func unsupported(param, format string, args ...any) error {
	return openaicompat.ParamError(param, fmt.Sprintf(format, args...))
}

// invalid is the client error for a malformed request: 400 invalid_request.
func invalid(format string, args ...any) error {
	return openaicompat.RequestError(fmt.Sprintf(format, args...))
}

// errorMessage returns the message of an Anthropic error object, either the
// value of the "error" member of an error event or response body or the
// object itself. It returns "" when there is none.
func errorMessage(raw json.RawMessage) string {
	obj, ok := openaicompat.Members(raw)
	if !ok {
		s, _ := openaicompat.String(raw)
		return s
	}
	if inner, has := obj.Get("error"); has {
		if m := errorMessage(inner); m != "" {
			return m
		}
	}
	return obj.GetString("message")
}

// bodyError is the provider failure for a 200 response whose body is an
// error object: the call is a failed attempt although the status was 2xx.
func bodyError(message string) error {
	return openaicompat.MidStreamError("anthropic returned an error: " + message)
}
