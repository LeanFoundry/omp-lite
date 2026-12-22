package openaicompat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// Target is what an adapter needs from a deployment to call the provider.
// It holds the API key; never log it.
type Target struct {
	// Provider is the deployment's provider id (settings.Deployment.Provider).
	Provider string
	// Model is the upstream model id, without any provider prefix.
	Model string
	// BaseURL is the deployment's base URL, or "" for the provider default.
	BaseURL string
	// APIKey is the deployment's API key, or "" when unset.
	APIKey       string
	APIVersion   string
	AzureADToken string
	// ExtraHeaders is params.extra_headers.
	ExtraHeaders map[string]string
	// ExtraBody is params.extra_body, merged into the provider body last.
	ExtraBody map[string]any
	// DropParams is params.drop_params, removed from the final provider body.
	DropParams map[string]bool
	// SystemMessages is params.system_messages: "" sends the system items of
	// a Responses input as they are, SystemAsDeveloper and
	// SystemAsInstructions rewrite them (RewriteSystemMessages).
	SystemMessages string
}

// ResolveTarget reads the deployment fields and parameters the adapters use.
// It fails when a parameter has the wrong type.
func ResolveTarget(dep *settings.Deployment) (Target, error) {
	t := Target{Provider: dep.Provider, Model: dep.Model, BaseURL: dep.BaseURL, APIKey: dep.APIKey}
	var err error
	if t.APIVersion, err = optionalString(dep.Params, "api_version"); err != nil {
		return Target{}, err
	}
	if t.AzureADToken, err = optionalString(dep.Params, "azure_ad_token"); err != nil {
		return Target{}, err
	}
	if v, ok := dep.Params["extra_headers"]; ok && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return Target{}, errors.New("params.extra_headers is not a mapping")
		}
		t.ExtraHeaders = make(map[string]string, len(m))
		for k, hv := range m {
			// Only strings and numbers render as header values.
			switch x := hv.(type) {
			case string:
				t.ExtraHeaders[k] = x
			case int, int64, float64:
				t.ExtraHeaders[k] = fmt.Sprint(x)
			default:
				return Target{}, fmt.Errorf("params.extra_headers[%q] is not a string", k)
			}
		}
	}
	if v, ok := dep.Params["extra_body"]; ok && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return Target{}, errors.New("params.extra_body is not a mapping")
		}
		t.ExtraBody = m
	}
	if v, ok := dep.Params["drop_params"]; ok && v != nil {
		t.DropParams, err = parseDropParams(v)
		if err != nil {
			return Target{}, err
		}
	}
	if t.SystemMessages, err = optionalString(dep.Params, "system_messages"); err != nil {
		return Target{}, err
	}
	switch t.SystemMessages {
	case "", SystemAsDeveloper, SystemAsInstructions:
	default:
		return Target{}, fmt.Errorf("params.system_messages is %q; use %q or %q", t.SystemMessages, SystemAsDeveloper, SystemAsInstructions)
	}
	return t, nil
}

func parseDropParams(v any) (map[string]bool, error) {
	out := map[string]bool{}
	switch values := v.(type) {
	case []string:
		for _, key := range values {
			out[key] = true
		}
	case []any:
		for i, item := range values {
			key, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("params.drop_params[%d] is not a string", i)
			}
			out[key] = true
		}
	default:
		return nil, errors.New("params.drop_params is not a list")
	}
	return out, nil
}

func optionalString(params map[string]any, key string) (string, error) {
	v, ok := params[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("params.%s is not a string", key)
	}
	return s, nil
}

// ReasoningAutoSummary reports whether SERVING_REASONING_AUTO_SUMMARY is
// "true" (any case): translations to the Responses API then ask for an
// automatic reasoning summary. lookup nil means os.LookupEnv.
func ReasoningAutoSummary(lookup func(string) (string, bool)) bool {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	v, _ := lookup("SERVING_REASONING_AUTO_SUMMARY")
	return strings.ToLower(strings.TrimSpace(v)) == "true"
}

// sessionHeaders are the recognized caller session markers. Names remain
// distinct: forwarding one marker does not replace another marker's value.
var sessionHeaders = []string{
	"session_id", "conversation_id", "session-id", "thread-id",
	"X-Claude-Code-Session-Id", "x-session-id", "x-session-affinity",
	"X-KILOCODE-TASKID", "x-opencode-session",
}

// ValidSessionValue accepts an unambiguous HTTP-safe session identity, up to
// the extractor's 1024-byte bound. Identities are never truncated.
func ValidSessionValue(s string) bool {
	if len(s) > 1024 || strings.TrimSpace(s) == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if c < 0x20 || c > 0x7e || c == ',' {
			return false
		}
	}
	return true
}

// ForwardSessionHeaders copies only single, valid recognized caller markers.
// Callers choose when to apply it to retain their existing header precedence.
func ForwardSessionHeaders(dst, client http.Header) {
	for _, name := range sessionHeaders {
		if vs := client.Values(name); len(vs) == 1 && ValidSessionValue(vs[0]) {
			dst.Set(name, vs[0])
		}
	}
}

// ProjectSessionHeaders fills missing Messages or OpenRouter session headers
// after explicit headers have been applied. Chat and Responses use x-session-id
// with OpenRouter's 256-character limit; OpenAI does not promise header affinity.
// Other supplied markers remain available to compatible backends.
func ProjectSessionHeaders(h http.Header, protocol, sessionID string) {
	name, limit := "", 1024
	switch protocol {
	case adapter.APIMessages:
		name = "X-Claude-Code-Session-Id"
	case adapter.APIChatCompletions, adapter.APIResponses:
		name, limit = "x-session-id", 256
	}
	for _, marker := range sessionHeaders {
		vs := h.Values(marker)
		if len(vs) != 1 || !ValidSessionValue(vs[0]) {
			h.Del(marker)
		} else if marker == name && limit == 256 {
			// Keep the winning explicit identity, hashing rather than truncating
			// values that exceed the provider's limit or would be HTTP-trimmed.
			if value := projectedSessionID(vs[0], limit); value != vs[0] {
				h.Set(marker, value)
			}
		}
	}
	if name == "" || h.Get(name) != "" {
		return
	}
	if value := projectedSessionID(sessionID, limit); value != "" {
		h.Set(name, value)
	}
}

// projectedSessionID preserves HTTP-safe identities within the wire limit.
// Longer, Unicode, comma-containing or padded identities use a stable digest.
// Invalid extractor inputs cannot create outgoing headers.
func projectedSessionID(id string, limit int) string {
	if len(id) > 1024 || strings.TrimSpace(id) == "" || !utf8.ValidString(id) {
		return ""
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return ""
		}
	}
	if len(id) <= limit && ValidSessionValue(id) && strings.TrimSpace(id) == id {
		return id
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(id)))
}

// ContentTypeJSON is the Content-Type of a JSON provider body.
const ContentTypeJSON = "application/json"

// BuildHeaders returns the provider request headers: the caller's valid
// session headers, Content-Type contentType (ContentTypeJSON), then Authorization from the API
// key, then the deployment's extra_headers, which override earlier values.
//
// When the API key is empty no Authorization header is sent; process-wide
// provider keys are never read.
func BuildHeaders(t Target, client http.Header, protocol, sessionID, contentType string) http.Header {
	h := make(http.Header)
	ForwardSessionHeaders(h, client)
	h.Set("Content-Type", contentType)
	SetProviderAuth(h, t, false)
	keys := make([]string, 0, len(t.ExtraHeaders))
	for k := range t.ExtraHeaders {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.Set(k, t.ExtraHeaders[k])
	}
	ProjectSessionHeaders(h, protocol, sessionID)
	return h
}

// MergeExtraBody applies the deployment's extra_body to body: each key
// replaces the body's member of the same name. Keys are applied in sorted
// order because Go maps have no order.
func MergeExtraBody(body *Object, extra map[string]any) {
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		body.Set(k, extra[k])
	}
}

// SendError is a failed HTTP exchange without a response.
type SendError struct {
	Err error
	// MaybeSent is true when the request headers were written, so the
	// provider may have received the request.
	MaybeSent bool
}

func (e *SendError) Error() string { return e.Err.Error() }

// Unwrap returns the transport error.
func (e *SendError) Unwrap() error { return e.Err }

// Post sends one POST request. A request that failed before any byte was
// written is retried once on a new connection. Redirects are not followed.
// Failures are returned as *SendError.
func Post(ctx context.Context, client *http.Client, endpoint string, header http.Header, body []byte) (*http.Response, error) {
	return send(ctx, client, endpoint, header, func() io.Reader { return bytes.NewReader(body) }, int64(len(body)))
}

func send(ctx context.Context, client *http.Client, endpoint string, header http.Header, body func() io.Reader, size int64) (*http.Response, error) {
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var err error
	for try := range 2 {
		var wrote atomic.Bool
		trace := &httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }}
		req, rerr := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, endpoint, body())
		if rerr != nil {
			return nil, &SendError{Err: rerr}
		}
		if req.ContentLength == 0 {
			req.ContentLength = size
		}
		req.Header = header.Clone()
		resp, derr := noRedirect.Do(req)
		if derr == nil {
			return resp, nil
		}
		err = &SendError{Err: derr, MaybeSent: wrote.Load()}
		if wrote.Load() || ctx.Err() != nil || try == 1 {
			break
		}
	}
	return nil, err
}

// ReadLimited reads at most limit bytes of r. It reports whether the body
// was longer.
func ReadLimited(r io.Reader, limit int) ([]byte, bool, error) {
	return ReadLimitedSized(r, limit, 0)
}

// ReadLimitedSized is ReadLimited for a body whose length is expected to be
// size bytes (an HTTP Content-Length; 0 or less when unknown). The buffer is
// allocated once at that size, capped at limit, instead of growing by
// reallocation, which holds up to twice the body at its peak. A body longer
// than size still reads in full.
func ReadLimitedSized(r io.Reader, limit int, size int64) ([]byte, bool, error) {
	lr := io.LimitReader(r, int64(limit)+1)
	capacity := int64(512)
	if size > 0 {
		capacity = min(size, int64(limit)) + 1
	}
	buf := make([]byte, 0, capacity)
	var err error
	for {
		if len(buf) == cap(buf) {
			buf = append(buf, 0)[:len(buf)]
		}
		var n int
		n, err = lr.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			break
		}
	}
	if len(buf) > limit {
		return buf[:limit], true, err
	}
	return buf, false, err
}
