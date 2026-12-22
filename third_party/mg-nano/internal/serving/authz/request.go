package authz

import (
	"encoding/json"
	"net/http"
)

// Machine codes of the denials this package returns. They are the OpenAI
// error code and the call log error_code of the denied request.
const (
	CodeInvalidAPIKey      = "invalid_api_key"
	CodeServiceUnavailable = "service_unavailable"
)

// Request is the part of an incoming HTTP request that authorization reads.
type Request struct {
	// Route is the URL path, for example "/v1/messages".
	Route string
	// Method is the HTTP method, for example "POST".
	Method string
	// Headers are the request headers.
	Headers http.Header
	// Body is the decoded JSON request body; nil for requests without one.
	// Authorization reads the end-user fields from it, never the model.
	Body map[string]any
	// Model is the model group the request asks for, "" for a request that
	// names none. The caller resolves it: the body model of a JSON request,
	// a form field of an upload, or the default group of an API whose
	// protocol has no model field. Every model allowlist and model-scoped
	// budget checks this field and nothing else.
	Model string
	// PeerIP is the host part of the TCP peer address, without the port.
	PeerIP string
}

// Principal is who made the request. Accounting and the call log use it to
// attribute cost and usage.
type Principal struct {
	// KeyHash is the SHA-256 hex of the API key, or "master" for the master
	// key. It is the call log api_key.
	KeyHash string
	// IsMaster is true when the request used the master key.
	IsMaster bool
	// IsAdmin is true for the master key and for a key whose user has the
	// admin role.
	IsAdmin bool
	// KeyName is the key's alias, or "".
	KeyName string
	// UserID, UserRole and UserEmail describe the key's owner.
	UserID    string
	UserRole  string
	UserEmail string
	// TeamID and TeamName describe the key's team, or "".
	TeamID   string
	TeamName string
	// ProjectID and ProjectName describe the key's project, or "".
	ProjectID   string
	ProjectName string
	// OrgID is the key's organization, else the team's, or "".
	OrgID string
	// EndUserID is the end user id of the request, or "".
	EndUserID string
	// Tags are the key's tags. They are attribution only and never reject.
	Tags []string
	// KeyMetadata, TeamMetadata and OrgMetadata are the decoded metadata
	// objects of the key, its team and its organization.
	KeyMetadata  map[string]any
	TeamMetadata map[string]any
	OrgMetadata  map[string]any

	// The fields below feed the x-mg-key-* response headers; nil means unset.

	// Spend is the key's spend in its current budget period.
	Spend float64
	// MaxBudget is the key's max cost for the period.
	MaxBudget *float64
	// TPMLimit and RPMLimit are the key's token and request limits.
	TPMLimit *int64
	RPMLimit *int64
}

// Denial is a rejected request. It implements error.
type Denial struct {
	// Status is the HTTP status code.
	Status int
	// Code is the machine code (Code* constants): the OpenAI error code and
	// the call log error_code.
	Code string
	// Message is the client-facing message. It contains no secrets.
	Message string
	// Type is the error type: authentication_error, permission_error,
	// rate_limit_error, invalid_request_error or api_error.
	Type string
	// Param is the request field the denial is about, or "".
	Param string
	// Scope is the budget scope for budget_exceeded (key, user, team,
	// team_member, organization or end_user), else "".
	Scope string
	// Headers are extra response headers, such as Retry-After.
	Headers map[string]string
	// Cause is the store error behind a service_unavailable denial. It is
	// never sent to the client.
	Cause error
	// APIKey is the call log api_key of the denied request: the SHA-256 hex
	// of the presented credential, "master" for the master key, "" when no
	// credential was sent.
	APIKey string
	// Principal is set once the key is known, so the denial can be logged
	// with its owner. It is nil for denials before the key lookup.
	Principal *Principal
}

// Error implements error.
func (d *Denial) Error() string {
	if d.Cause != nil {
		return "authz: " + d.Code + ": " + d.Message + ": " + d.Cause.Error()
	}
	return "authz: " + d.Code + ": " + d.Message
}

// Unwrap returns the store error behind a service_unavailable denial.
func (d *Denial) Unwrap() error { return d.Cause }

// Body returns the OpenAI error body.
func (d *Denial) Body() []byte {
	e := map[string]any{"message": d.Message, "type": d.Type, "param": nil, "code": d.Code}
	if d.Param != "" {
		e["param"] = d.Param
	}
	return mustJSON(map[string]any{"error": e})
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		// Only strings and nil are marshalled; this cannot fail.
		panic(err)
	}
	return b
}

func newDenial(status int, code, typ, msg string) *Denial {
	return &Denial{Status: status, Code: code, Type: typ, Message: msg}
}

func authDenial(code, msg string) *Denial {
	return newDenial(http.StatusUnauthorized, code, "authentication_error", msg)
}
