// Package accounting turns the end of a proxied request into one call log
// record and delivers it to reporting.
//
// The server builds one immutable Outcome per logical request and hands it
// to a Writer. The Writer prices the token usage with the deployment's price
// document, builds the CallLog, queues it in memory and
// sends it to the sink in batches. Delivery is at least once and
// idempotent by request_id: a record may be sent again after a failed
// acknowledgement.
//
// Spend counters are not written here; authorization increments them.
package accounting

import (
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
	"github.com/LeanFoundry/mg-nano/internal/shared/pricing"
)

// Status is the outcome of a request.
type Status string

// Call statuses.
const (
	StatusSuccess Status = "success"
	StatusFailure Status = "failure"
)

// Call types: the route family that served the request. Each is also a
// metrics route label (metrics.routes).
const (
	CallTypeChat            = "chat"
	CallTypeImageGeneration = "image_generation"
	CallTypeImageEdit       = "image_edit"
)

// ErrorInfo describes a failure.
type ErrorInfo struct {
	// Code is the machine code of the error contract (invalid_api_key,
	// rate_limit_exceeded, upstream_error, ...).
	Code string
	// Message is the client-facing message; it never holds a secret.
	Message string
}

// Outcome is everything accounting needs to know about one logical request.
// Build it once when the request ends and do not change it after Handoff.
type Outcome struct {
	// RequestID is the x-mg-request-id value of the request.
	RequestID string
	Status    Status
	// CallType is CallTypeChat and Endpoint the request path.
	CallType string
	Endpoint string

	// Started and Ended bound the request. FirstToken is the time of the
	// first output event; zero means none arrived.
	Started    time.Time
	Ended      time.Time
	FirstToken time.Time

	// APIKey is the SHA-256 hex of the client key, or "master". An outcome
	// without it is not logged.
	APIKey         string
	KeyName        string
	UserID         string
	TeamID         string
	ProjectID      string
	OrganizationID string
	EndUser        string
	// SessionID is the session marker sessionid.Extract found (the one
	// session affinity uses) or a generated id; TraceID the trace id
	// of the request; ClientIP the address after trusted-proxy resolution.
	SessionID string
	TraceID   string
	ClientIP  string
	// Tags are attribution only: body metadata tags, x-mg-tags and the tags
	// of the key and team.
	Tags []string

	// RequestedModel is the model name supplied by the client before any defaulting or routing.
	RequestedModel string
	// Model is the upstream model id of the serving deployment, the
	// requested group when the request failed before routing.
	Model        string
	ModelGroup   string
	DeploymentID string
	Provider     string
	// UpstreamBase is the base URL that was called.
	UpstreamBase string
	MCPTool      string

	// Usage is the usage of the final attempt only: the attempts that
	// failed before it are not billed and do not add to it.
	Usage stream.Usage
	// Price and PriceRef are the serving deployment's price document and its
	// id (settings.Deployment.Price and PriceRef); nil Price means the
	// deployment is unpriced and costs 0.
	Price    *pricing.Document
	PriceRef string
	// Request holds the request fields price conditions test (image size and
	// quality), as the client sent them.
	Request Request
	// FeePercent is the deployment's provider fee in percent
	// (settings.Deployment.FeePercent). The provider cost is the base cost
	// plus this share of it; 0 means no fee.
	FeePercent float64
	// MarginPercent is the deployment's markup in percent
	// (settings.Deployment.MarginPercent). The call is charged the provider
	// cost plus this share of it; 0 means no margin.
	MarginPercent float64
	// Generation is the settings version the request was admitted with; it
	// scopes the once-per-version note about an unpriced deployment.
	Generation uint64

	// Error describes the failure, set for StatusFailure.
	Error *ErrorInfo

	// Attempts is the number of upstream attempts, Retries the retries inside
	// the model group and Fallbacks the groups tried after the first.
	Attempts  int
	Retries   int
	Fallbacks int
	// OverheadMS is the gateway time excluding upstream time, 0 when not
	// measured.
	OverheadMS float64
	// StreamIncomplete names why an answer ended before its terminal event, or
	// before the response was delivered ("client_disconnect" or
	// "provider_error"): a stream. The outcome is a success
	// priced on the usage the provider reported, because the provider
	// bills it.
	StreamIncomplete string
	// ClientWriteFailed marks completed provider work whose delivery to the
	// client failed. It does not discard observed usage or cost.
	ClientWriteFailed bool
	// Metadata is the parsed x-mg-metadata object, nil when absent.
	Metadata map[string]any

	// RequestBody is the client request object; the record takes
	// metadata.user_id from it.
	RequestBody map[string]any
}
