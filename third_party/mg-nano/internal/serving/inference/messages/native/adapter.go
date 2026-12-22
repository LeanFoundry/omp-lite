// Package native is the adapter for deployments whose provider speaks the
// Anthropic Messages API (adapter.FamilyNative): provider anthropic and
// Claude models on azure_ai. It sends the client's Messages request with
// the deployment's defaults merged in, checks every streamed event with the
// stream state machine, and reports usage in disjoint token classes.
package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// Default limits used when the Adapter fields are zero.
const (
	DefaultMaxEventBytes = 4 << 20
	DefaultMaxJSONBytes  = 32 << 20
	DefaultMaxErrorBytes = 1 << 20
)

// defaultBaseURL is the Anthropic API base used when a deployment has none.
const defaultBaseURL = "https://api.anthropic.com"

// maxHTTPAttempts is the number of times a request is sent when the
// provider rejects a thinking block signature: once as is, once without
// thinking blocks.
const maxHTTPAttempts = 2

// Adapter sends attempts to an Anthropic Messages provider. The zero value
// is ready to use.
type Adapter struct {
	// Env looks up SERVING_ANTHROPIC_BETA_HEADERS_URL and
	// SERVING_ANTHROPIC_BETA_HEADERS_FILE. nil means os.LookupEnv.
	Env func(name string) (string, bool)
	// MaxEventBytes limits one provider SSE event.
	MaxEventBytes int
	// MaxJSONBytes limits a non-streaming provider response body.
	MaxJSONBytes int
	// MaxErrorBytes limits how much of a provider error body is kept.
	MaxErrorBytes int
}

var _ adapter.Adapter = (*Adapter)(nil)

// CheckDeployment returns an error when the native adapter cannot send
// requests for dep.
func CheckDeployment(dep *settings.Deployment) error {
	if dep == nil {
		return errors.New("no deployment")
	}
	if dep.Provider != "anthropic" && dep.Provider != "azure_ai" {
		return fmt.Errorf("native Messages for provider %q is not implemented", dep.Provider)
	}
	t, err := openaicompat.ResolveTarget(dep)
	if err != nil {
		return err
	}
	if dep.Provider == "azure_ai" && t.BaseURL == "" {
		return errors.New("azure_ai needs a base_url")
	}
	return nil
}

// Start builds and sends the provider request and returns once the provider
// accepted it with a 2xx status.
//
// A provider status of 400 whose body reports an invalid thinking signature
// is retried once with every thinking and redacted_thinking block removed
// from the messages and the thinking param dropped. Any other non-2xx
// status, and the second 400, is returned as *adapter.ProviderError.
func (a *Adapter) Start(ctx context.Context, client *http.Client, at *adapter.Attempt) (adapter.Response, error) {
	if at == nil || at.Request == nil {
		return nil, errors.New("attempt without request")
	}
	dep, req := at.Deployment, at.Request
	if err := CheckDeployment(dep); err != nil {
		return nil, err
	}
	target, err := openaicompat.ResolveTarget(dep)
	if err != nil {
		return nil, err
	}

	b, perr := buildBody(req.Body, dep.Params, target.Model, req.Stream, target.DropParams)
	if perr != nil {
		return nil, perr
	}
	endpoint := completeURL(target)
	header := a.buildHeaders(target, req.Header, b)
	openaicompat.ProjectSessionHeaders(header, adapter.APIMessages, req.SessionID)

	body := encode(b.fields)
	if target.Provider == "azure_ai" {
		body = openaicompat.StripAzureCacheScope(body)
	}
	for attempt := range maxHTTPAttempts {
		resp, err := openaicompat.Post(ctx, client, endpoint, header, body)
		if err != nil {
			var se *openaicompat.SendError
			maybeSent := false
			if errors.As(err, &se) {
				maybeSent, err = se.MaybeSent, se.Err
			}
			return nil, openaicompat.TransportError(ctx, err, maybeSent, at.Timeout)
		}
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			return newResponse(ctx, resp, req.Stream, a.limit(a.MaxEventBytes, DefaultMaxEventBytes), a.limit(a.MaxJSONBytes, DefaultMaxJSONBytes)), nil
		}
		text, readErr := readError(resp, a.limit(a.MaxErrorBytes, DefaultMaxErrorBytes))
		if attempt+1 < maxHTTPAttempts && resp.StatusCode == http.StatusBadRequest && isInvalidThinkingSignature(text) {
			if body, err = stripThinkingForRetry(b); err != nil {
				return nil, err
			}
			if target.Provider == "azure_ai" {
				body = openaicompat.StripAzureCacheScope(body)
			}
			continue
		}
		pe := openaicompat.StatusError(target.Provider, resp.StatusCode, []byte(text), resp.Header)
		if readErr != nil {
			pe.Err = fmt.Errorf("%w (reading error body: %v)", pe.Err, readErr)
		}
		return nil, pe
	}
	return nil, errors.New("unreachable: thinking-signature retry loop ended")
}

// stripThinkingForRetry removes thinking and redacted_thinking blocks from
// the messages and the top-level thinking param, and re-encodes the body.
func stripThinkingForRetry(b *built) ([]byte, error) {
	for i, f := range b.fields {
		if f.key != "messages" {
			continue
		}
		stripped, err := stripThinking(f.raw, allThinking)
		if err != nil {
			return nil, err
		}
		b.fields[i].raw = stripped
	}
	b.fields = removeField(b.fields, "thinking")
	return encode(b.fields), nil
}

// completeURL is the Messages endpoint of the deployment: the Azure AI
// endpoint for azure_ai, else the base URL (default https://api.anthropic.com)
// with /v1/messages appended unless it already ends in /messages.
func completeURL(t openaicompat.Target) string {
	if t.Provider == "azure_ai" {
		return openaicompat.AzureMessagesEndpoint(t.BaseURL)
	}
	base := t.BaseURL
	if base == "" {
		base = defaultBaseURL
	}
	// A trailing slash would give //v1/messages, which proxies answer with a redirect.
	base = strings.TrimRight(base, "/")
	if !strings.HasSuffix(base, "/messages") {
		base += "/v1/messages"
	}
	return base
}

func (a *Adapter) limit(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// readError reads at most limit bytes of an error body and closes it.
func readError(resp *http.Response, limit int) (string, error) {
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)))
	return string(data), err
}
