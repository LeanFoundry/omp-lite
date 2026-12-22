// Package native serves POST /v1/chat/completions for OpenAI-compatible
// deployments (openai, custom_openai, deepseek, hosted_vllm, azure,
// azure_ai, openrouter): the client's Chat Completions body is sent to
// <base_url>/chat/completions with the deployment's model, connection
// options and request defaults, and the provider answer is returned in the
// same protocol with the model restamped to the requested group and the
// usage normalized.
package native

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// Default limits used when the Adapter fields are zero. They match the
// other adapters.
const (
	DefaultMaxEventBytes = 4 << 20
	DefaultMaxJSONBytes  = 32 << 20
	DefaultMaxErrorBytes = 1 << 20
)

// providers are the providers that serve Chat Completions with an
// OpenAI-compatible POST <base_url>/chat/completions.
var providers = map[string]bool{"openai": true, "custom_openai": true, "deepseek": true, "hosted_vllm": true, "azure": true, "azure_ai": true, "openrouter": true}

// Adapter passes Chat Completions attempts through to an OpenAI-compatible
// provider. The zero value is ready to use.
type Adapter struct {
	// MaxEventBytes limits one provider SSE event.
	MaxEventBytes int
	// MaxJSONBytes limits a non-streaming provider response body.
	MaxJSONBytes int
	// MaxErrorBytes limits how much of a provider error body is kept.
	MaxErrorBytes int
}

var _ adapter.Adapter = (*Adapter)(nil)

// CheckDeployment returns an error when this adapter cannot serve dep: an
// unsupported provider, a malformed connection parameter, or a provider
// that needs a base URL the deployment does not set.
func CheckDeployment(dep *settings.Deployment) error {
	if dep == nil {
		return errors.New("no deployment")
	}
	t, err := openaicompat.ResolveTarget(dep)
	if err != nil {
		return err
	}
	if !providers[t.Provider] {
		return fmt.Errorf("chat completions for provider %q is not implemented", t.Provider)
	}
	if t.Provider != "openai" && t.Provider != "openrouter" && t.BaseURL == "" {
		return fmt.Errorf("provider %q needs a base_url", t.Provider)
	}
	return nil
}

// Start builds and sends the provider request and returns once the provider
// accepted it with a 2xx status. A failure before that point is a
// *adapter.ProviderError.
func (a *Adapter) Start(ctx context.Context, client *http.Client, at *adapter.Attempt) (adapter.Response, error) {
	if at == nil || at.Request == nil {
		return nil, errors.New("attempt without request")
	}
	dep, req := at.Deployment, at.Request
	if err := CheckDeployment(dep); err != nil {
		return nil, err
	}
	target, _ := openaicompat.ResolveTarget(dep)

	clientBody, err := openaicompat.ParseObject(req.Body)
	if err != nil {
		return nil, openaicompat.RequestError(fmt.Sprintf("the request body is not a JSON object: %v", err))
	}
	kwargs, err := openaicompat.MergeDeployment(clientBody, dep.Params)
	if err != nil {
		return nil, err
	}
	pr, err := buildRequest(kwargs, target, req)
	if err != nil {
		return nil, openaicompat.RequestError(err.Error())
	}

	endpoint := openaicompat.ProviderEndpoint(target, openaicompat.RouteChatCompletions)
	header := openaicompat.BuildHeaders(target, req.Header, adapter.APIChatCompletions, req.SessionID, openaicompat.ContentTypeJSON)

	resp, err := openaicompat.Post(ctx, client, endpoint, header, pr.body)
	if err != nil {
		maybeSent := false
		var se *openaicompat.SendError
		if errors.As(err, &se) {
			maybeSent = se.MaybeSent
			err = se.Err
		}
		return nil, openaicompat.TransportError(ctx, err, maybeSent, at.Timeout)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		text, _, _ := openaicompat.ReadLimited(resp.Body, limit(a.MaxErrorBytes, DefaultMaxErrorBytes))
		return nil, openaicompat.StatusError(target.Provider, resp.StatusCode, text, resp.Header)
	}
	r := newResponse(ctx, resp, req, target.Provider, pr.includeUsage,
		limit(a.MaxEventBytes, DefaultMaxEventBytes), limit(a.MaxJSONBytes, DefaultMaxJSONBytes))
	r.searches = pr.searches
	return r, nil
}

func limit(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}
