package websearch

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// DefaultTimeout bounds one web_search call, matching the extension.
	DefaultTimeout = 120 * time.Second

	defaultAttemptTimeout = 30 * time.Second

	defaultRetries    = 2
	defaultBackoff    = 100 * time.Millisecond
	maxResponseBytes  = 8 << 20
	maxErrorBodyBytes = 500
	searchUserAgent   = "omp-lite/0.1"
)

// Attempt records one route outcome for error reporting.
type Attempt struct {
	Model   string
	Outcome string
}

// Update is one streaming progress line: "Searching with <model>." or
// "Fallback: <previous> (<outcome>) -> <model>.".
type Update struct {
	Text     string
	Model    string
	Attempts []Attempt
}

// Response is one completed search.
type Response struct {
	Model    string
	Sources  []Source
	Text     string
	Attempts []Attempt
	Seconds  float64
}

// Client executes searches over an ordered route list.
type Client struct {
	Routes     []Route
	Key        string
	HTTP       *http.Client
	MaxRetries int
	Backoff    time.Duration
	Now        func() time.Time
	Progress   func(Update)
	// attemptTimeout bounds one request, so a hanging route leaves time for the
	// next one.
	attemptTimeout time.Duration
}

// NewClient validates the routes and installs the production defaults.
func NewClient(routes []Route, key string, httpClient *http.Client) (*Client, error) {
	if err := ValidateRoutes(routes); err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: DefaultTimeout}
	}
	return &Client{
		Routes:     routes,
		Key:        key,
		HTTP:       httpClient,
		MaxRetries: defaultRetries,
		Backoff:    defaultBackoff,
		Now:        time.Now,

		attemptTimeout: defaultAttemptTimeout,
	}, nil
}

type callError struct {
	message   string
	outcome   string
	retryable bool
}

// Search tries each route in order. Network errors, HTTP 408, 429 and 5xx are
// retried (MaxRetries extra attempts) and then fall through to the next route;
// every other failure stops immediately and returns the redacted provider
// message.
func (c *Client) Search(ctx context.Context, params Params) (*Response, error) {
	if c == nil {
		return nil, fmt.Errorf("websearch: nil client")
	}
	if err := ValidateRoutes(c.Routes); err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.Key) == "" {
		return nil, fmt.Errorf("websearch: no credential available")
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	limit := EffectiveLimit(params)
	started := time.Now()
	attempts := make([]Attempt, 0, len(c.Routes))
	for _, route := range c.Routes {
		body, err := BuildRequest(route, params, limit, now())
		if err != nil {
			return nil, fmt.Errorf("%s", Redact(err.Error(), c.Key))
		}
		c.report(route, attempts)
		outcome := ""
		for attempt := 0; attempt <= c.MaxRetries; attempt++ {
			if attempt > 0 {
				if err := wait(ctx, c.Backoff*time.Duration(attempt)); err != nil {
					return nil, err
				}
			}
			raw, callErr := c.post(ctx, route, body)
			if callErr == nil {
				sources, parseErr := ParseSources(route.Model, raw)
				if parseErr != nil {
					attempts = append(attempts, Attempt{Model: route.Model, Outcome: "invalid response"})
					return nil, fmt.Errorf("%s", Redact(parseErr.Error(), c.Key))
				}
				if len(sources) > limit {
					sources = sources[:limit]
				}
				attempts = append(attempts, Attempt{Model: route.Model, Outcome: "completed"})
				return &Response{
					Model:    route.Model,
					Sources:  sources,
					Text:     FormatSources(sources),
					Attempts: attempts,
					Seconds:  time.Since(started).Seconds(),
				}, nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if !callErr.retryable {
				attempts = append(attempts, Attempt{Model: route.Model, Outcome: callErr.outcome})
				return nil, fmt.Errorf("%s", Redact(callErr.message, c.Key))
			}
			outcome = callErr.outcome
		}
		attempts = append(attempts, Attempt{Model: route.Model, Outcome: outcome})
	}
	parts := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		parts = append(parts, fmt.Sprintf("%s (%s)", attempt.Model, attempt.Outcome))
	}
	return nil, fmt.Errorf("search failed on every configured model: %s", strings.Join(parts, " -> "))
}

func (c *Client) report(route Route, attempts []Attempt) {
	if c.Progress == nil {
		return
	}
	update := Update{Model: route.Model, Attempts: append([]Attempt(nil), attempts...)}
	if len(attempts) == 0 {
		update.Text = "Searching with " + route.Model + "."
	} else {
		previous := attempts[len(attempts)-1]
		update.Text = fmt.Sprintf("Fallback: %s (%s) -> %s.", previous.Model, previous.Outcome, route.Model)
	}
	c.Progress(update)
}

func (c *Client) post(ctx context.Context, route Route, body []byte) ([]byte, *callError) {
	// Its expiry reads as a network error while ctx itself is still live.
	attempt := ctx
	if c.attemptTimeout > 0 {
		var cancel context.CancelFunc
		attempt, cancel = context.WithTimeout(ctx, c.attemptTimeout)
		defer cancel()
	}
	request, err := http.NewRequestWithContext(attempt, http.MethodPost, Endpoint(route), bytes.NewReader(body))
	if err != nil {
		return nil, &callError{message: fmt.Sprintf("%s search failed: %v", route.Model, err), outcome: "request error"}
	}
	request.Header.Set("Authorization", "Bearer "+c.Key)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", searchUserAgent)
	response, err := c.HTTP.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &callError{message: ctx.Err().Error(), outcome: "canceled"}
		}
		return nil, &callError{message: "network error", outcome: "network error", retryable: true}
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, maxErrorBodyBytes))
		message := fmt.Sprintf("%s search failed (HTTP %d).", route.Model, response.StatusCode)
		if text := strings.TrimSpace(string(detail)); text != "" {
			message += " " + text
		}
		return nil, &callError{
			message:   message,
			outcome:   fmt.Sprintf("HTTP %d", response.StatusCode),
			retryable: response.StatusCode == http.StatusRequestTimeout || response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500,
		}
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return nil, &callError{message: fmt.Sprintf("%s search failed reading response: %v", route.Model, err), outcome: "read error", retryable: true}
	}
	if len(payload) > maxResponseBytes {
		return nil, &callError{message: fmt.Sprintf("%s search response exceeds %d bytes", route.Model, maxResponseBytes), outcome: "oversized response"}
	}
	return payload, nil
}

func wait(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Redact replaces a credential with a placeholder in an error message.
func Redact(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "[redacted]")
}
