package provider

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

func TestHTTPErrorTruncatesOnRuneBoundary(t *testing.T) {
	err := httpError(500, strings.Repeat("a", 4095)+"é tail", "")
	if !utf8.ValidString(err.Message) {
		t.Fatalf("message is not valid UTF-8 at its tail: %q", err.Message[len(err.Message)-8:])
	}
	if err.Message != strings.Repeat("a", 4095)+"..." {
		t.Fatalf("message tail = %q", err.Message[len(err.Message)-8:])
	}
}

func TestHTTPErrorRedactsKeyBeforeTruncating(t *testing.T) {
	key := "sk-secret-key-1234567890"
	err := httpError(500, strings.Repeat("a", 4090)+key, key)
	if strings.Contains(err.Message, "sk-") {
		t.Fatalf("message leaks part of the key: %q", err.Message[len(err.Message)-16:])
	}
}

func TestTransportErrorPermanentFailuresAreNotRetryable(t *testing.T) {
	permanent := []error{
		&url.Error{Op: "Post", URL: "https://host", Err: x509.UnknownAuthorityError{}},
		&url.Error{Op: "Post", URL: "ftp://host", Err: errors.New(`unsupported protocol scheme "ftp"`)},
		&url.Error{Op: "Post", URL: "https://host", Err: errors.New("proxyconnect tcp: Proxy Authentication Required")},
	}
	for _, err := range permanent {
		if got := transportError(err, ""); got.Retryable {
			t.Errorf("transportError(%v) = %+v, want not retryable", err, got)
		}
	}
	transient := &url.Error{Op: "Post", URL: "https://host", Err: errors.New("connection refused")}
	if got := transportError(transient, ""); !got.Retryable {
		t.Errorf("transportError(%v) = %+v, want retryable", transient, got)
	}
}

func TestRetryAfterHeader(t *testing.T) {
	date := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	cases := []struct {
		name    string
		headers map[string]string
		min     time.Duration
		max     time.Duration
	}{
		{"none", nil, 0, 0},
		{"seconds", map[string]string{"Retry-After": "30"}, 30 * time.Second, 30 * time.Second},
		{"fractional", map[string]string{"Retry-After": "1.5"}, 1500 * time.Millisecond, 1500 * time.Millisecond},
		{"millis", map[string]string{"Retry-After-Ms": "250"}, 250 * time.Millisecond, 250 * time.Millisecond},
		{"longer wins", map[string]string{"Retry-After-Ms": "250", "Retry-After": "2"}, 2 * time.Second, 2 * time.Second},
		{"date", map[string]string{"Retry-After": date}, 80 * time.Second, 90 * time.Second},
		{"past date", map[string]string{"Retry-After": "Wed, 21 Oct 2015 07:28:00 GMT"}, 0, 0},
		{"junk", map[string]string{"Retry-After": "soon"}, 0, 0},
		{"negative", map[string]string{"Retry-After": "-5"}, 0, 0},
	}
	for _, c := range cases {
		h := http.Header{}
		for k, v := range c.headers {
			h.Set(k, v)
		}
		if got := retryAfter(h); got < c.min || got > c.max {
			t.Errorf("%s: retryAfter = %v, want within [%v, %v]", c.name, got, c.min, c.max)
		}
	}
}

func TestClassifyHTTPStatuses(t *testing.T) {
	cases := []struct {
		status    int
		kind      string
		retryable bool
	}{
		{400, "validation", false},
		{401, "auth", false},
		{403, "auth", false},
		{404, "validation", false},
		{408, "timeout", true},
		{422, "validation", false},
		{429, "rate_limit", true},
		{500, "server", true},
		{502, "server", true},
		{503, "server", true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			err := Classify(&Error{StatusCode: tc.status})
			if err.Kind != tc.kind {
				t.Fatalf("kind = %q, want %q", err.Kind, tc.kind)
			}
			if err.Retryable != tc.retryable {
				t.Fatalf("retryable = %v, want %v", err.Retryable, tc.retryable)
			}
			if got := Retryable(&Error{StatusCode: tc.status}); got != tc.retryable {
				t.Fatalf("Retryable() = %v, want %v", got, tc.retryable)
			}
		})
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestClassifyTransportAndAbort(t *testing.T) {
	network := Classify(&url.Error{Op: "Post", URL: "http://example.invalid", Err: errors.New("connection refused")})
	if network.Kind != "network" || !network.Retryable || network.StatusCode != 0 {
		t.Fatalf("network = %+v", network)
	}
	var netErr net.Error = timeoutError{}
	timeout := Classify(&url.Error{Op: "Post", URL: "http://example.invalid", Err: netErr})
	if timeout.Kind != "timeout" || !timeout.Retryable {
		t.Fatalf("timeout = %+v", timeout)
	}

	aborted := Classify(context.Canceled)
	if aborted.Kind != "aborted" || aborted.Retryable {
		t.Fatalf("canceled = %+v", aborted)
	}
	wrapped := Classify(fmt.Errorf("stream: %w", context.Canceled))
	if wrapped.Kind != "aborted" || wrapped.Retryable {
		t.Fatalf("wrapped canceled = %+v", wrapped)
	}
	deadline := Classify(context.DeadlineExceeded)
	if deadline.Kind != "timeout" || !deadline.Retryable {
		t.Fatalf("deadline = %+v", deadline)
	}
	plainReset := Classify(errors.New("read tcp: connection reset by peer"))
	if plainReset.Kind != "network" || !plainReset.Retryable {
		t.Fatalf("plain reset = %+v", plainReset)
	}
	plainTimeout := Classify(errors.New("dial tcp: i/o timeout"))
	if plainTimeout.Kind != "timeout" || !plainTimeout.Retryable {
		t.Fatalf("plain timeout = %+v", plainTimeout)
	}
	if got := Classify(nil); got == nil {
		t.Fatal("Classify(nil) = nil")
	}
	if Retryable(nil) {
		t.Fatal("nil error must not be retryable")
	}
}

func TestBilledImageNeverRetries(t *testing.T) {
	inner := &Error{StatusCode: 500, Kind: "server", Message: "upstream reset", Retryable: true}
	billed := &BilledError{Err: inner}
	classified := Classify(billed)
	if classified.Retryable {
		t.Fatalf("billed error retryable: %+v", classified)
	}
	if Retryable(billed) {
		t.Fatal("Retryable(billed) = true")
	}
	if !strings.Contains(classified.Error(), "upstream reset") {
		t.Fatalf("lost inner detail: %q", classified.Error())
	}

	// A type that reports billing directly is honored as well.
	direct := &Error{Kind: "image", Message: "image generation failed", Retryable: true}
	if Classify(direct).Retryable {
		t.Fatal("image kind must not retry")
	}
}

func TestHTTPErrorRedactsAPIKey(t *testing.T) {
	secret := "sk-test-very-secret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"error":{"message":"invalid key %s (Bearer %s)"}}`, secret, secret)
	}))
	defer srv.Close()

	p := &openAITransport{model: config.ResolvedModel{Model: "fixture/text", API: "openai-completions", BaseURL: srv.URL + "/v1"}}
	_, err := runRequest(t, context.Background(), p, Request{APIKey: secret, Stream: func(agent.StreamEvent) error { return nil }})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks API key: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected redaction marker: %v", err)
	}
}

func TestNewRejectsUnknownAPI(t *testing.T) {
	if _, err := New(config.ResolvedModel{Key: "x/y", API: "google-generative-ai"}); err == nil {
		t.Fatal("expected unsupported api error")
	}
	if _, err := New(config.ResolvedModel{Key: "x/y", API: ""}); err == nil {
		t.Fatal("expected missing api error")
	}
	if _, err := New(config.ResolvedModel{Key: "x/y", API: "openai-completions"}); err != nil {
		t.Fatalf("openai transport: %v", err)
	}
	if _, err := New(config.ResolvedModel{Key: "x/y", API: "anthropic-messages"}); (err == nil) != config.SupportedAPIs["anthropic-messages"] {
		t.Fatalf("anthropic transport: %v", err)
	}
}

// runRequest drives one transport, collecting normalized events. A nil-return
// callback keeps reading, so the transport's own terminal error is returned.
func runRequest(t *testing.T, ctx context.Context, p Provider, req Request) ([]agent.StreamEvent, error) {
	t.Helper()
	var events []agent.StreamEvent
	if req.Stream == nil {
		req.Stream = func(agent.StreamEvent) error { return nil }
	}
	// The gateway rejects a request without messages; a real one has some.
	if len(req.Messages) == 0 {
		req.Messages = []agent.Message{{Role: agent.RoleUser, Content: []agent.ContentPart{{Type: "text", Text: "hi"}}}}
	}
	inner := req.Stream
	req.Stream = func(ev agent.StreamEvent) error {
		events = append(events, ev)
		return inner(ev)
	}
	err := p.Stream(ctx, req)
	return events, err
}

func loadFixture(t *testing.T, name string) *Fixture {
	t.Helper()
	path := filepath.Join("..", "..", "testdata", name, "cases.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	fixture, err := LoadFixture(data)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	return fixture
}

// startChunkServer serves fixture chunks with a flush between each, so the
// transport sees them as separate SSE reads.
func startChunkServer(t *testing.T, c Case) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		contentType := c.ContentType
		if contentType == "" {
			contentType = "text/event-stream"
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(c.Status)
		flusher, _ := w.(http.Flusher)
		for _, chunk := range c.Chunks {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fixtureProvider(t *testing.T, name string, model config.ResolvedModel, baseURL string) Provider {
	t.Helper()
	model.API = name
	model.BaseURL = baseURL
	p, err := New(model)
	if err != nil {
		t.Fatalf("new %s: %v", name, err)
	}
	return p
}

func normalizeMaps(t *testing.T, maps []map[string]any) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(maps)
	if err != nil {
		t.Fatalf("marshal maps: %v", err)
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal maps: %v", err)
	}
	return out
}

// canonicalEvents converts normalized StreamEvents plus the terminal error
// into the M0 probe shape the fixtures compare against. Error events are
// replaced by the returned classified error so the HTTP status is visible.
func canonicalEvents(t *testing.T, events []agent.StreamEvent, err error) []map[string]any {
	t.Helper()
	out := make([]map[string]any, 0, len(events)+1)
	for _, ev := range events {
		switch ev.Type {
		case "text", "thinking":
			out = append(out, map[string]any{"type": ev.Type, "delta": ev.Delta})
		case "tool_call":
			if ev.ToolCall == nil {
				continue
			}
			out = append(out, map[string]any{
				"type":      "tool",
				"id":        ev.ToolCall.ID,
				"name":      ev.ToolCall.Name,
				"arguments": ev.ToolCall.Arguments,
			})
		case "usage":
			if ev.Usage == nil {
				continue
			}
			usage := map[string]any{
				"type":         "usage",
				"inputTokens":  ev.Usage.InputTokens,
				"outputTokens": ev.Usage.OutputTokens,
			}
			if ev.Usage.CacheReadTokens > 0 {
				usage["cacheReadTokens"] = ev.Usage.CacheReadTokens
			}
			out = append(out, usage)
		case "done":
			out = append(out, map[string]any{"type": "done"})
		case "error":
			// The returned error carries the status; skip the event itself.
		}
	}
	if err != nil {
		classified := Classify(err)
		terminal := map[string]any{"type": "error", "retryable": classified.Retryable}
		if classified.StatusCode > 0 {
			terminal["httpStatus"] = classified.StatusCode
		}
		out = append(out, terminal)
	}
	return normalizeMaps(t, out)
}

// gatewayDifferences are the accepted changes against the recorded events
// since requests go through the embedded gateway (README: "Model requests: what differs from omp").
// The gateway turns a malformed upstream frame into a retryable stream
// error, a cut stream into one without an HTTP status, and a refused
// connection into HTTP 502.
var gatewayDifferences = map[string][]map[string]any{
	"malformed-json":   {{"type": "text", "delta": "ok"}, {"type": "error", "retryable": true}},
	"truncated-stream": {{"type": "text", "delta": "partial"}, {"type": "error", "retryable": true}},
	"network-failure":  {{"type": "error", "httpStatus": 502, "retryable": true}},
}

func TestFixtureCases(t *testing.T) {
	for _, name := range []string{"openai-completions", "anthropic-messages"} {
		t.Run(name, func(t *testing.T) {
			if !config.SupportedAPIs[name] {
				t.Skip("needs the embedded gateway; this is a nogateway build")
			}
			fixture := loadFixture(t, name)
			for _, c := range fixture.Cases {
				if c.AbortAfterChunks > 0 {
					continue // abort needs an interactive server; see TestAbortMidStream
				}
				t.Run(c.ID, func(t *testing.T) {
					want, wantAborted, err := c.ExpectedEvents()
					if err != nil {
						t.Fatalf("decode expect: %v", err)
					}
					if wantAborted {
						t.Fatalf("fixture %s expects abort but has no abortAfterChunks", c.ID)
					}
					base := "http://127.0.0.1:1/v1"
					var p Provider
					if !c.NetworkFailure {
						srv := startChunkServer(t, c)
						base = srv.URL + "/v1"
					}
					p = fixtureProvider(t, name, config.ResolvedModel{Model: "fixture/text"}, base)
					events, runErr := runRequest(t, context.Background(), p, Request{
						APIKey: "fixture-key",
					})
					got := canonicalEvents(t, events, runErr)
					if accepted, ok := gatewayDifferences[c.ID]; ok && config.SupportedAPIs["anthropic-messages"] {
						want = normalizeMaps(t, accepted)
					}
					if !reflect.DeepEqual(got, want) {
						gotJSON, _ := json.Marshal(got)
						wantJSON, _ := json.Marshal(want)
						t.Fatalf("events mismatch\n got: %s\nwant: %s", gotJSON, wantJSON)
					}
				})
			}
		})
	}
}

func TestTerminalEventCarriesRetryAfter(t *testing.T) {
	var got agent.StreamEvent
	err := terminal(func(ev agent.StreamEvent) error { got = ev; return nil }, &Error{StatusCode: 429, Retryable: true, RetryAfter: 30 * time.Second})
	if got.RetryAfter != 30*time.Second || Classify(err).RetryAfter != 30*time.Second {
		t.Fatalf("event RetryAfter = %v, err = %v, want 30s", got.RetryAfter, err)
	}
}

func TestShouldRetryHeader(t *testing.T) {
	for value, want := range map[string]bool{"false": true, " False ": true, "true": false, "": false, "0": false} {
		h := http.Header{}
		h.Set("X-Should-Retry", value)
		if got := noReplay(h); got != want {
			t.Errorf("x-should-retry %q: noReplay = %v, want %v", value, got, want)
		}
	}
}

func TestTerminalEventCarriesNoReplay(t *testing.T) {
	var got agent.StreamEvent
	err := terminal(func(ev agent.StreamEvent) error { got = ev; return nil }, &Error{StatusCode: 503, Retryable: true, NoReplay: true})
	if !got.NoReplay || !Classify(err).NoReplay {
		t.Fatalf("event NoReplay = %v, err = %+v, want true on both", got.NoReplay, Classify(err))
	}
}

// A prompt the provider refused for its content is refused again on a retry,
// even when the refusal arrives with a transient status.
func TestPromptPolicyRefusalIsNotRetryable(t *testing.T) {
	const refusal = "Invalid prompt: your prompt was flagged as potentially violating our usage policy. Please try again."
	if httpError(500, refusal, "").Retryable {
		t.Error("a 500 carrying the refusal is retryable")
	}
	if chunkError(&oaChunkError{Message: refusal, Type: "server_error"}, "").Retryable {
		t.Error("a stream error carrying the refusal is retryable")
	}
	if !httpError(500, "your prompt was too popular", "").Retryable {
		t.Error("an ordinary 500 is not retryable")
	}
}
