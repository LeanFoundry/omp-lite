// Package chat is the POST /v1/chat/completions API (OpenAI Chat
// Completions) and its alias POST /chat/completions.
//
// The API chooses an adapter family per deployment: FamilyOpenAI sends the
// request to an OpenAI-compatible Chat Completions endpoint
// (inference/chat/native), FamilyAnthropic translates it to the Anthropic
// Messages API (inference/chat/viamessages) and FamilyResponses translates it
// to the OpenAI Responses API (inference/chat/viaresponses).
package chat

import (
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/accounting"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/inference/chat/native"
	"github.com/LeanFoundry/mg-nano/internal/serving/inference/chat/viamessages"
	"github.com/LeanFoundry/mg-nano/internal/serving/server"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// The adapter families of the chat route (server.FamilyKey.Family).
const (
	// FamilyOpenAI is an OpenAI-compatible Chat Completions provider.
	FamilyOpenAI = "openai"
	// FamilyAnthropic is a provider that speaks the Anthropic Messages API.
	FamilyAnthropic = "anthropic"
	// FamilyResponses is a deployment declared as a Responses API model
	// (info mode "responses").
	FamilyResponses = "responses"
)

// ChatCompletionsAPI is POST /v1/chat/completions and POST /chat/completions.
type ChatCompletionsAPI struct{}

var _ server.API = ChatCompletionsAPI{}

// Name implements server.API.
func (ChatCompletionsAPI) Name() string { return adapter.APIChatCompletions }

// Route implements server.API.
func (ChatCompletionsAPI) Route() string { return accounting.CallTypeChat }

// Routes implements server.API.
func (ChatCompletionsAPI) Routes() []string {
	return []string{"/v1/chat/completions", "/chat/completions"}
}

// ErrorBody implements server.API: errors use the OpenAI body.
func (ChatCompletionsAPI) ErrorBody(r *server.Rejection) (int, []byte) {
	return server.OpenAIErrorBody(r)
}

// ErrorEvent implements server.API: a data-only chunk, no [DONE] after it.
func (ChatCompletionsAPI) ErrorEvent(r *server.Rejection) stream.Event {
	return server.OpenAIErrorEvent(r)
}

// Modes implements server.API: chat and responses deployments, the latter
// through the Responses API.
func (ChatCompletionsAPI) Modes() []string { return settings.TextModes }

// Family implements server.API. A deployment declared as a Responses model is
// served through the Responses API; Anthropic and Claude models on azure_ai
// through the Messages API; the OpenAI-compatible providers through Chat
// Completions. Other providers have no family.
func (ChatCompletionsAPI) Family(d *settings.Deployment) string {
	if d.Info.Mode.Has("responses") {
		return FamilyResponses
	}
	switch d.Provider {
	case "anthropic":
		return FamilyAnthropic
	case "azure_ai":
		if strings.Contains(strings.ToLower(d.Model), "claude") {
			return FamilyAnthropic
		}
		return FamilyOpenAI
	case "openai", "custom_openai", "deepseek", "hosted_vllm", "azure", "openrouter":
		return FamilyOpenAI
	}
	return ""
}

// Begin implements server.API.
func (ChatCompletionsAPI) Begin(c *server.Call) *server.Rejection {
	return server.ValidateInput(adapter.APIChatCompletions, c.Obj)
}

// CheckDeployment implements server.API: a request that sets a parameter the
// provider does not accept cannot use the deployment unless the gateway or the
// deployment drops unsupported parameters.
func (ChatCompletionsAPI) CheckDeployment(c *server.Call, d *settings.Deployment, family string) *server.Rejection {
	drop := c.V.Gateway.DropUnsupportedParams || server.Truthy(d.Params["drop_unsupported_params"])
	var pe *adapter.ProviderError
	switch family {
	case FamilyOpenAI:
		pe = native.CheckRequest(drop, d, c.Obj)
	case FamilyAnthropic:
		pe = viamessages.CheckRequest(drop, c.Obj)
	}
	if pe == nil {
		return nil
	}
	return server.Reject(pe.ClientStatus, pe.Code, pe.Param, pe.Message)
}
