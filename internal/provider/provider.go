package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

// Request is one provider call. The transport owns wire shaping; callers own
// conversation state and receive normalized deltas through Stream.
type Request struct {
	Model    config.ResolvedModel
	APIKey   string
	System   string
	Messages []agent.Message
	Tools    []agent.Tool
	// Stream receives text/thinking/tool_call/usage/done/error events in order.
	// A non-nil error stops the stream and is returned to the caller.
	Stream func(agent.StreamEvent) error
}

// Provider is one wire transport bound to one resolved model.
type Provider interface {
	Stream(ctx context.Context, req Request) error
}

// Error is a classified provider failure. Message is already redacted: it
// never contains the API key the request was sent with.
type Error struct {
	StatusCode int    // 0 for transport errors
	Kind       string // network | timeout | auth | rate_limit | server | validation | aborted | unknown
	Message    string // redacted
	Retryable  bool
	// RetryAfter is the delay the provider asked for (Retry-After); 0 if none.
	RetryAfter time.Duration
	// NoReplay marks a transient failure the provider ruled out replaying
	// (x-should-retry: false): the same model is not tried again, but the
	// fallback chain still applies.
	NoReplay bool
}

// Error implements error.
func (e *Error) Error() string {
	if e == nil {
		return "provider: error"
	}
	kind := e.Kind
	if kind == "" {
		kind = "unknown"
	}
	message := e.Message
	if message == "" {
		message = "provider request failed"
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("provider: %s error (HTTP %d): %s", kind, e.StatusCode, message)
	}
	return fmt.Sprintf("provider: %s error: %s", kind, message)
}

// New returns the Chat Completions transport for every supported API: the
// embedded gateway translates to the model's own API.
func New(m config.ResolvedModel) (Provider, error) {
	switch {
	case config.SupportedAPIs[m.API]:
		return &openAITransport{model: m}, nil
	case m.API == "":
		return nil, &Error{Kind: "validation", Message: "model has no api configured", Retryable: false}
	default:
		return nil, &Error{
			Kind:      "validation",
			Message:   fmt.Sprintf("unsupported api %q for %s", m.API, m.Key),
			Retryable: false,
		}
	}
}

// ListRequest is one model-catalog fetch. BaseURL is the provider API base
// (usually ending in /v1); HTTP may be nil for the default client.
type ListRequest struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
}

// APIClient is a provider transport that can also enumerate its models.
type APIClient interface {
	Provider
	ListModels(ctx context.Context, req ListRequest) ([]string, error)
}

// errNoStream rejects a request without an event sink; transports cannot
// deliver a stream to nobody.
var errNoStream = errors.New("provider: nil stream callback")

func emit(stream func(agent.StreamEvent) error, ev agent.StreamEvent) error {
	if stream == nil {
		return nil
	}
	return stream(ev)
}

func emitText(stream func(agent.StreamEvent) error, kind, delta string) error {
	if delta == "" {
		return nil
	}
	return emit(stream, agent.StreamEvent{Type: kind, Delta: delta})
}

// terminal delivers one error event and returns the classified error. A
// callback that stops on the event wins, because it carries caller intent.
func terminal(stream func(agent.StreamEvent) error, err error) error {
	if err == nil {
		return nil
	}
	classified := Classify(err)
	if cbErr := emit(stream, agent.StreamEvent{Type: "error", Error: classified.Message, Retryable: classified.Retryable, ErrorKind: classified.Kind, RetryAfter: classified.RetryAfter, NoReplay: classified.NoReplay}); cbErr != nil {
		return cbErr
	}
	return classified
}

// cutUTF8 returns at most limit bytes of s, ending on a rune boundary.
func cutUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// redactSecrets removes every spelling of the request credential that could
// have been echoed by a provider, gateway or transport error.
func redactSecrets(message, apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return message
	}
	message = strings.ReplaceAll(message, apiKey, "[redacted]")
	message = strings.ReplaceAll(message, "Bearer "+apiKey, "Bearer [redacted]")
	return message
}

// requestClient returns the caller's client when supplied. Streaming must not
// inherit a short default timeout, so http.DefaultClient is the fallback.
func requestClient(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	return http.DefaultClient
}

// apiEndpoint joins a configured API base with a dialect suffix. A base with
// a version segment (/v1, /v2beta, /v1beta/openai, ...) is used verbatim; a
// base without one gets the canonical /v1 prefix.
func apiEndpoint(base, suffix string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return suffix
	}
	if u, err := url.Parse(base); err == nil {
		for _, segment := range strings.Split(u.Path, "/") {
			if versionSegment.MatchString(segment) {
				return base + suffix
			}
		}
	}
	return base + "/v1" + suffix
}

// versionSegment matches v<digits> with an optional tag such as beta or alpha1.
var versionSegment = regexp.MustCompile(`^v[0-9]+([a-z][a-z0-9]*)?$`)
