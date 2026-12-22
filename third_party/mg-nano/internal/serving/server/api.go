package server

import (
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// API is one inbound API serving provides, such as POST /v1/messages. The
// request flow (handler.go, call.go, outcome.go) is shared; an API only says
// what differs between the routes. Implementations live in inference/messages,
// inference/chat and inference/responses and hold no per-request state.
type API interface {
	// Name is the inbound API name: adapters receive it as
	// adapter.Request.API, and Handler.Families is keyed by it.
	Name() string
	// Route is the route family: accounting.CallTypeChat. It is the metrics route
	// label and the call log call_type.
	Route() string
	// Routes are the POST paths NewMux serves with this API.
	Routes() []string
	// ErrorBody renders a rejection in the error format of the API and
	// returns the HTTP status to send with it. The OpenAI-shaped APIs call
	// OpenAIErrorBody and the Messages API AnthropicErrorBody; an API with a
	// vendor format builds its body from r.Status, Code, Param and Message.
	ErrorBody(r *Rejection) (status int, body []byte)
	// ErrorEvent is the stream event that ends a stream that failed after
	// its first byte. Only APIs that stream need a real format.
	ErrorEvent(r *Rejection) stream.Event
	// Modes are the values of info.mode the API serves; "" is the default
	// mode and must be listed for an API that serves it. A deployment none
	// of whose modes is listed never serves the API, and a fallback group's
	// such deployment is skipped.
	Modes() []string
	// Family names the adapter family that serves deployment d for this API;
	// "" means the API cannot serve it. It does not see the request, because
	// health checks ask the same question.
	Family(d *settings.Deployment) string
	// Begin runs once the body is read (by ParseRequest when the API has
	// one, else as a JSON object with a non-empty string model), before
	// authentication and routing. It validates the body and returns the
	// rejection to send. It must not write anything anywhere.
	//
	// An API may also implement RequestParser (a body that is not a JSON
	// object with a model) and UsageEstimator (the budget
	// hold). An adapter response may implement adapter.RawResponse (an answer
	// that is not JSON).
	Begin(c *Call) *Rejection
	// CheckDeployment rejects a candidate deployment that this request cannot
	// use although its family's Check accepted it; nil when it can.
	CheckDeployment(c *Call, d *settings.Deployment, family string) *Rejection
}

// FamilyKey identifies the adapter family serving one inbound API.
type FamilyKey struct {
	API    string // API.Name()
	Family string // API.Family result
}

// Family is one protocol adapter and the check that decides which
// deployments it can serve.
type Family struct {
	Adapter adapter.Adapter
	Check   func(*settings.Deployment) error
}
