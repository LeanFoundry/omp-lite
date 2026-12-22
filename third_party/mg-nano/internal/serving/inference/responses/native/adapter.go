// Package native is the adapter for POST /v1/responses on deployments whose
// provider speaks the OpenAI Responses API itself (openai, azure,
// hosted_vllm, openrouter). It builds the provider body from the client body,
// sends it to the provider's /responses endpoint and relays the answer with
// the response id and model rewritten for the client.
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

// Adapter sends /v1/responses attempts. The zero value is ready to use.
//
// The client id and model of the answer are rewritten only for requests of
// the Responses API itself (Request.API == adapter.APIResponses): the id
// becomes the respid encoding of the deployment id and the provider id.
// Other adapters that call this one on behalf of another API read the
// provider's own ids.
type Adapter struct {
	// MaxEventBytes limits one provider stream event.
	MaxEventBytes int
	// MaxJSONBytes limits a non-streaming provider response body.
	MaxJSONBytes int
	// MaxErrorBytes limits how much of a provider error body is kept.
	MaxErrorBytes int
}

var _ adapter.Adapter = (*Adapter)(nil)

// CheckDeployment returns an error when this adapter cannot send requests
// for dep.
func CheckDeployment(dep *settings.Deployment) error {
	if dep == nil {
		return errors.New("no deployment")
	}
	t, err := openaicompat.ResolveTarget(dep)
	if err != nil {
		return err
	}
	switch t.Provider {
	case "openai", "openrouter":
	case "azure", "hosted_vllm":
		if t.BaseURL == "" {
			return fmt.Errorf("provider %s needs a base_url", t.Provider)
		}
	default:
		return fmt.Errorf("provider %s has no Responses API", t.Provider)
	}
	return nil
}

// Start builds and sends the provider request and returns once the provider
// accepted it. A provider failure before that point is an
// *adapter.ProviderError.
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
	clientBody, err := openaicompat.ParseObject(req.Body)
	if err != nil {
		return nil, openaicompat.RequestError(fmt.Sprintf("request body: %v", err))
	}
	body, err := buildBody(clientBody, dep.Params, target)
	if err != nil {
		return nil, err
	}
	data, err := body.MarshalJSON()
	if err != nil {
		return nil, err
	}
	header := openaicompat.BuildHeaders(target, req.Header, adapter.APIResponses, req.SessionID, openaicompat.ContentTypeJSON)

	resp, err := openaicompat.Post(ctx, client, openaicompat.ProviderEndpoint(target, openaicompat.RouteResponses), header, data)
	if err != nil {
		maybeSent := false
		var se *openaicompat.SendError
		if errors.As(err, &se) {
			maybeSent = se.MaybeSent
		}
		return nil, openaicompat.TransportError(ctx, err, maybeSent, at.Timeout)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		text, _, _ := openaicompat.ReadLimited(resp.Body, limit(a.MaxErrorBytes, DefaultMaxErrorBytes))
		return nil, openaicompat.StatusError(target.Provider, resp.StatusCode, text, resp.Header)
	}
	r := &response{
		ctx: ctx, resp: resp, isStream: req.Stream, timeout: at.Timeout,
		depID: dep.ID, group: req.Model, wrapID: req.API == adapter.APIResponses,
		reqID: resp.Header.Get("x-request-id"), provider: target.Provider,
	}
	if req.Stream {
		r.events = openaicompat.NewSSEReader(resp.Body, limit(a.MaxEventBytes, DefaultMaxEventBytes))
		return r, nil
	}
	defer resp.Body.Close()
	text, over, err := openaicompat.ReadLimited(resp.Body, limit(a.MaxJSONBytes, DefaultMaxJSONBytes))
	if err != nil {
		return nil, openaicompat.TransportError(ctx, err, true, at.Timeout)
	}
	if over {
		return nil, openaicompat.MidStreamError("upstream response is too large")
	}
	if err := r.readJSON(text); err != nil {
		return nil, err
	}
	return r, nil
}

func limit(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}
