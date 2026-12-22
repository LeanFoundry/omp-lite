// Package viaresponses serves POST /v1/chat/completions on deployments that
// speak the OpenAI Responses API: the Chat Completions body is translated into
// a Responses request, which inference/responses/native sends, and the
// Responses answer or event stream is translated back into a chat completion
// or chat completion chunks.
package viaresponses

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/inference/responses/native"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// Adapter serves chat attempts through a Responses adapter. Responses owns the
// provider transport (the zero value uses a native.Adapter); Env is the
// environment lookup that controls the reasoning auto-summary.
type Adapter struct {
	Responses adapter.Adapter
	Env       func(string) (string, bool)
}

var _ adapter.Adapter = (*Adapter)(nil)

// CheckDeployment returns an error when the Responses transport cannot serve
// dep.
func CheckDeployment(dep *settings.Deployment) error {
	return native.CheckDeployment(dep)
}

// Start translates the chat request, sends it through the Responses adapter
// and returns the answer in chat form. A failure before the provider accepted
// the request is an *adapter.ProviderError.
func (a *Adapter) Start(ctx context.Context, client *http.Client, at *adapter.Attempt) (adapter.Response, error) {
	if at == nil || at.Request == nil {
		return nil, errors.New("attempt without request")
	}
	dep := at.Deployment
	if err := native.CheckDeployment(dep); err != nil {
		return nil, err
	}
	body, err := openaicompat.ParseObject(at.Request.Body)
	if err != nil {
		return nil, openaicompat.RequestError("request body: " + err.Error())
	}
	// The chat defaults are merged and translated here. The transport copy of
	// the deployment keeps only its connection params, so the Responses
	// adapter does not merge the defaults a second time.
	defaults := make(map[string]any, len(dep.Params))
	connection := make(map[string]any, len(dep.Params))
	for key, value := range dep.Params {
		if openaicompat.ConnectionParams[key] {
			connection[key] = value
		} else {
			defaults[key] = value
		}
	}
	merged, err := openaicompat.MergeDeployment(body, defaults)
	if err != nil {
		return nil, openaicompat.RequestError(err.Error())
	}
	mergedBody, err := merged.MarshalJSON()
	if err != nil {
		return nil, err
	}
	responsesBody, err := ResponsesRequest(mergedBody, dep.Model, openaicompat.ReasoningAutoSummary(a.Env))
	if err != nil {
		return nil, openaicompat.RequestError(err.Error())
	}
	innerDep := *dep
	innerDep.Params = connection
	req := *at.Request
	req.Body = responsesBody
	inner := *at
	inner.Deployment, inner.Request = &innerDep, &req
	target := a.Responses
	if target == nil {
		target = &native.Adapter{}
	}
	resp, err := target.Start(ctx, client, &inner)
	if err != nil {
		return nil, err
	}
	if at.Request.Stream {
		includeUsage := false
		if raw, ok := merged.Get("stream_options"); ok {
			if options, ok := openaicompat.Members(raw); ok {
				value, _ := options.Get("include_usage")
				includeUsage = openaicompat.Truthy(value)
			}
		}
		return NewStream(resp, at.Request.Model, includeUsage), nil
	}
	return &jsonResponse{Response: resp, model: at.Request.Model, id: newChatID(), created: time.Now().Unix()}, nil
}

func newChatID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("chatcmpl-%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// jsonResponse converts the Responses object the wrapped response returns.
type jsonResponse struct {
	adapter.Response
	model   string
	id      string
	created int64
}

func (r *jsonResponse) JSON() ([]byte, error) {
	body, err := r.Response.JSON()
	if err != nil {
		return nil, err
	}
	return ResponseJSON(body, r.model, r.id, r.created)
}
