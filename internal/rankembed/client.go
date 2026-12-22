// Package rankembed calls the /rerank and /embeddings endpoints of a gateway
// for the rerank and embeddings tools. It validates the response and returns
// the exact raw JSON so callers can persist it without re-encoding. Every
// error is classified and redacted before it leaves this package.
package rankembed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// MaxDocuments bounds one rerank request.
	MaxDocuments = 100
	// MaxDocumentBytes bounds one rerank document.
	MaxDocumentBytes = 64 << 10
	// MaxEmbeddingItems bounds one embeddings batch.
	MaxEmbeddingItems = 256
	// MaxEmbeddingItemBytes bounds one embedding input string.
	MaxEmbeddingItemBytes = 32 << 10

	requestTimeout   = 300 * time.Second
	maxResponseBytes = 64 << 20
	maxErrorRunes    = 500
	maxErrorBytes    = 8 << 10
)

// KeyFunc resolves the credential for a provider entry. It must not log the
// returned secret.
type KeyFunc func(ctx context.Context, provider string) (string, error)

// Options configures New.
type Options struct {
	// Provider is the models.yml provider whose credential is sent.
	Provider string
	// BaseURL is the gateway root. Without one, calls are refused.
	BaseURL string
	// KeyFor resolves the credential. Required.
	KeyFor KeyFunc
	// HTTPClient overrides the HTTP client; nil installs a bounded default.
	HTTPClient *http.Client
}

// Client talks to one gateway. It is safe for concurrent use.
type Client struct {
	provider string
	baseURL  string
	keyFor   KeyFunc
	http     *http.Client
}

// New builds a client.
func New(opts Options) (*Client, error) {
	if opts.KeyFor == nil {
		return nil, errors.New("rankembed: KeyFor is required")
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: requestTimeout}
	}
	cloned := *httpClient
	if cloned.Timeout == 0 {
		cloned.Timeout = requestTimeout
	}
	if cloned.CheckRedirect == nil {
		cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("rankembed: redirects are not followed")
		}
	}
	return &Client{provider: opts.Provider, baseURL: strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/"), keyFor: opts.KeyFor, http: &cloned}, nil
}

// redactFunc redacts the request credential from a message and bounds it.
type redactFunc func(string) string

// post sends one JSON body and returns the raw 2xx response body plus a
// redactor for any message the caller derives from that body. The caller owns
// response validation.
func (c *Client) post(ctx context.Context, op, path string, body any) ([]byte, redactFunc, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, requestTimeout)
		defer cancel()
	}

	if c.baseURL == "" {
		return nil, nil, &Error{Op: op, Kind: "validation", Message: fmt.Sprintf("no gateway address: set %s.baseUrl in config.yml, or baseUrl of provider %q in models.yml", op, c.provider)}
	}
	key, err := c.keyFor(ctx, c.provider)
	key = strings.TrimSpace(key)
	if err != nil {
		return nil, nil, &Error{Op: op, Kind: "auth", Message: capMessage(redact(err.Error(), key), maxErrorRunes)}
	}
	if key == "" {
		return nil, nil, &Error{Op: op, Kind: "auth", Message: fmt.Sprintf("no credential is configured for provider %q", c.provider)}
	}
	redactMessage := func(message string) string {
		return capMessage(redact(message, key), maxErrorRunes)
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return nil, nil, &Error{Op: op, Kind: "validation", Message: redactMessage("cannot encode request: " + err.Error())}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, &Error{Op: op, Kind: "validation", Message: redactMessage("cannot build request: " + err.Error())}
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		kind, message := transportKind(err)
		return nil, nil, &Error{Op: op, Kind: kind, Message: redactMessage(message)}
	}
	defer resp.Body.Close()

	failed := resp.StatusCode < 200 || resp.StatusCode > 299
	limit := int64(maxResponseBytes)
	if failed {
		// Only a short prefix of an error body is ever shown.
		limit = maxErrorBytes
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, &Error{Op: op, Kind: "network", Message: redactMessage("reading response: " + err.Error())}
	}
	if len(data) > maxResponseBytes {
		return nil, nil, &Error{Op: op, Kind: "server", Message: fmt.Sprintf("response exceeds %d bytes", maxResponseBytes)}
	}
	if failed {
		message := providerMessage(data)
		if message == "" {
			message = http.StatusText(resp.StatusCode)
		}
		return nil, nil, &Error{
			Op:         op,
			Kind:       statusKind(resp.StatusCode),
			StatusCode: resp.StatusCode,
			Message:    redactMessage(message),
		}
	}
	return data, redactMessage, nil
}

// statusKind maps an HTTP failure status to the package error kinds.
func statusKind(status int) string {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "auth"
	case status == http.StatusTooManyRequests:
		return "rate_limit"
	case status == http.StatusRequestTimeout:
		return "timeout"
	case status >= 500:
		return "server"
	case status >= 400:
		return "validation"
	default:
		return "server"
	}
}

// transportKind classifies a request error that never reached a response.
func transportKind(err error) (string, string) {
	switch {
	case errors.Is(err, context.Canceled):
		return "aborted", "request canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", "request timed out"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout", err.Error()
	}
	return "network", err.Error()
}

// providerMessage extracts a human-readable message from an error body.
func providerMessage(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}
	var envelope struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		if len(envelope.Error) > 0 && !isJSONNull(envelope.Error) {
			var text string
			if json.Unmarshal(envelope.Error, &text) == nil && text != "" {
				return text
			}
			var object struct {
				Message string `json:"message"`
				Detail  string `json:"detail"`
			}
			if json.Unmarshal(envelope.Error, &object) == nil {
				if object.Message != "" {
					return object.Message
				}
				if object.Detail != "" {
					return object.Detail
				}
			}
			return string(envelope.Error)
		}
		if envelope.Message != "" {
			return envelope.Message
		}
		if envelope.Detail != "" {
			return envelope.Detail
		}
	}
	return trimmed
}

// redact removes the credential from a message and collapses control
// characters so a provider body cannot inject terminal escapes.
func redact(message, key string) string {
	message = strings.TrimSpace(message)
	if key != "" {
		message = strings.ReplaceAll(message, key, "[redacted]")
		message = strings.ReplaceAll(message, "Bearer "+key, "Bearer [redacted]")
		if escaped := url.QueryEscape(key); escaped != key {
			message = strings.ReplaceAll(message, escaped, "[redacted]")
		}
	}
	var b strings.Builder
	b.Grow(len(message))
	for _, r := range message {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// capMessage truncates a message to limit runes, appending an ellipsis.
func capMessage(message string, limit int) string {
	if limit <= 0 {
		return message
	}
	runes := []rune(message)
	if len(runes) <= limit {
		return message
	}
	return string(runes[:limit]) + "…"
}

func isJSONNull(raw json.RawMessage) bool {
	return len(raw) == 0 || strings.TrimSpace(string(raw)) == "null"
}

// Error is a classified gateway failure. Message is redacted and bounded.
type Error struct {
	Op         string // rerank | embeddings
	Kind       string // auth | rate_limit | server | validation | timeout | network | aborted
	StatusCode int    // 0 when no response was received
	Message    string // redacted
}

// Error implements error.
func (e *Error) Error() string {
	if e == nil {
		return "rankembed: error"
	}
	kind := e.Kind
	if kind == "" {
		kind = "unknown"
	}
	message := e.Message
	if message == "" {
		message = "request failed"
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s: %s error (HTTP %d): %s", e.Op, kind, e.StatusCode, message)
	}
	return fmt.Sprintf("%s: %s error: %s", e.Op, kind, message)
}

// KindOf reports the classified kind of err, or "" when err is not an
// Error.
func KindOf(err error) string {
	var target *Error
	if errors.As(err, &target) {
		return target.Kind
	}
	return ""
}
