package openaicompat

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// Provider routes: the path suffix an endpoint ends in. ProviderEndpoint
// takes one of them.
const (
	RouteChatCompletions     = "/chat/completions"
	RouteResponses           = "/responses"
	RouteEmbeddings          = "/embeddings"
	RouteImageGenerations    = "/images/generations"
	RouteImageEdits          = "/images/edits"
	RouteAudioSpeech         = "/audio/speech"
	RouteAudioTranscriptions = "/audio/transcriptions"
	RouteRerank              = "/rerank"
)

// Azure API versions used when the deployment sets none. An explicit
// api-version query parameter in the base URL wins over the deployment's
// version; unrelated query parameters survive.
const AzureChatAPIVersion = "2025-02-01-preview"
const AzureResponsesAPIVersion = "preview"

// AzureAPIVersion is the generally available Azure OpenAI version that
// serves embeddings, DALL-E image generation and audio transcription on the
// deployments path. It is the default of those routes. The gpt-image models
// need AzureEditsAPIVersion for generation (see azureDefaultVersion).
const AzureAPIVersion = "2024-10-21"

// AzureEditsAPIVersion is the default for image edits and speech: the
// generally available version does not list them, the 2025-04-01-preview
// reference does.
const AzureEditsAPIVersion = "2025-04-01-preview"

func AzureV1(t Target) bool {
	return t.APIVersion == "v1" || t.APIVersion == "latest" || t.APIVersion == "preview" || strings.Contains(t.BaseURL, "/openai/v1")
}

// azureDefaultVersion is the api-version of a deployments-path route when
// neither the deployment nor the base URL sets one. model is the Azure
// deployment name: image generation of a gpt-image model needs the
// 2025-04-01-preview version, the generally available one serves DALL-E only.
func azureDefaultVersion(route, model string) string {
	switch route {
	case RouteImageEdits, RouteAudioSpeech:
		return AzureEditsAPIVersion
	case RouteImageGenerations:
		if strings.HasPrefix(strings.ToLower(model), "gpt-image") {
			return AzureEditsAPIVersion
		}
		return AzureAPIVersion
	case RouteEmbeddings, RouteAudioTranscriptions:
		return AzureAPIVersion
	}
	return AzureChatAPIVersion
}

// ProviderEndpoint is the URL of route (one of the Route constants) on the
// deployment's provider. The base URL is the provider's API root as for chat
// (https://api.openai.com/v1 by default): the route is appended unless the
// base already ends in it.
//
// Azure OpenAI addresses the model as a deployment: /openai/deployments/{model}{route}?api-version=,
// with the deployment name taken from the upstream model. With api_version
// v1, latest or preview, or a base URL that holds /openai/v1, it uses the v1
// API instead, /openai/v1{route}, which names the model in the body. Azure
// authenticates with the api-key header (or a Microsoft Entra bearer token,
// see SetProviderAuth) on every route.
//
// azure_ai sends embeddings (and chat) to <resource>.services.ai.azure.com/models. The image
// and audio routes go to the Azure deployments path, /openai/deployments/{model}{route}, which
// a Foundry resource serves next to the Model Inference API (that API has no audio or image
// routes). OpenRouter generates images at /images, its Image API. Rerank goes to a Cohere path: a base
// that ends in /v1/rerank or /v2/rerank is kept, one that ends in /v1, /v2 or
// /providers/cohere/v2 gets /rerank, any other gets /v1/rerank.
func ProviderEndpoint(t Target, route string) string {
	base := t.BaseURL
	if base == "" {
		if t.Provider == "openrouter" {
			base = "https://openrouter.ai/api/v1"
		} else {
			base = "https://api.openai.com/v1"
		}
	}
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	path := strings.TrimRight(u.Path, "/")
	responses := route == RouteResponses
	version := t.APIVersion
	if queryVersion := u.Query().Get("api-version"); queryVersion != "" {
		version = queryVersion
		t.APIVersion = version
	}
	switch t.Provider {
	case "azure":
		if responses && version == "" {
			version = AzureResponsesAPIVersion
			t.APIVersion = version
		}
		if AzureV1(t) {
			if !strings.Contains(path, "/openai/v1") {
				if i := strings.Index(path, "/openai"); i >= 0 {
					path = path[:i] + "/openai/v1" + path[i+len("/openai"):]
				} else {
					path += "/openai/v1"
				}
			}
		} else if responses {
			if !strings.Contains(path, "/openai") {
				path += "/openai"
			}
			if version == "" {
				version = AzureResponsesAPIVersion
			}
		} else {
			if !strings.Contains(path, "/deployments/") && !strings.HasSuffix(path, route) {
				if !strings.HasSuffix(path, "/openai") {
					path += "/openai"
				}
				path += "/deployments/" + t.Model
			}
			if version == "" {
				version = azureDefaultVersion(route, t.Model)
			}
		}
	case "azure_ai":
		switch route {
		case RouteImageGenerations, RouteImageEdits, RouteAudioSpeech, RouteAudioTranscriptions:
			if !strings.Contains(path, "/deployments/") && !strings.HasSuffix(path, route) {
				if !strings.HasSuffix(path, "/openai") {
					path += "/openai"
				}
				path += "/deployments/" + t.Model
			}
			if version == "" {
				version = azureDefaultVersion(route, t.Model)
			}
		case RouteRerank:
			if !strings.HasSuffix(path, route) && !strings.HasSuffix(path, "/v1") && !strings.HasSuffix(path, "/v2") && !strings.HasSuffix(path, "/providers/cohere/v2") {
				path += "/v1"
			}
		default:
			if strings.HasSuffix(u.Hostname(), ".services.ai.azure.com") && !strings.HasSuffix(path, "/models") && !strings.HasSuffix(path, route) {
				path += "/models"
			}
		}
	case "hosted_vllm":
		if responses && !strings.HasSuffix(path, "/v1") && !strings.HasSuffix(path, route) {
			path += "/v1"
		}
	case "openrouter":
		if route == RouteImageGenerations {
			route = "/images"
		}
	}
	if !strings.HasSuffix(path, route) {
		path += route
	}
	u.Path = path
	q := u.Query()
	if q.Get("api-version") == "" && version != "" {
		q.Set("api-version", version)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func AzureMessagesEndpoint(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	path := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(path, "/v1/messages") {
		if i := strings.Index(path, "/anthropic"); i >= 0 {
			path = path[:i] + "/anthropic"
		} else {
			path += "/anthropic"
		}
		path += "/v1/messages"
	}
	u.Path = path
	return u.String()
}

// SetProviderAuth never reads caller credentials or process-wide provider keys.
func SetProviderAuth(h http.Header, t Target, messages bool) {
	h.Del("Authorization")
	h.Del("api-key")
	h.Del("x-api-key")
	if t.APIKey != "" {
		name := "Authorization"
		value := "Bearer " + t.APIKey
		if messages && t.Provider == "azure_ai" {
			name, value = "x-api-key", t.APIKey
		} else if t.Provider == "azure" || (t.Provider == "azure_ai" && azureAIKeyHeader(t.BaseURL)) {
			name, value = "api-key", t.APIKey
		}
		h.Set(name, value)
	} else if t.AzureADToken != "" {
		h.Set("Authorization", "Bearer "+t.AzureADToken)
	}
}

func azureAIKeyHeader(base string) bool {
	u, err := url.Parse(base)
	return err == nil && (strings.HasSuffix(u.Hostname(), ".services.ai.azure.com") || strings.HasSuffix(u.Hostname(), ".openai.azure.com"))
}

func ReasoningChatModel(model string) bool {
	name := model[strings.LastIndex(model, "/")+1:]
	return (strings.Contains(name, "gpt-5") && !strings.Contains(name, "gpt-5-chat")) || (len(name) > 1 && name[0] == 'o' && name[1] >= '0' && name[1] <= '9')
}

// TransformChatBody applies the provider-specific mappings after common Chat
// translation, including on the Messages and Responses completion bridges.
func TransformChatBody(body *Object, t Target) {
	transformProviderMessages(body, t)
	if t.Provider == "azure" || t.Provider == "azure_ai" {
		if raw, ok := body.Get("thinking"); ok {
			if thinking, ok := Members(raw); ok {
				if effort, enabled := ThinkingEffort(thinking); enabled {
					if _, exists := body.Get("reasoning_effort"); !exists {
						body.Set("reasoning_effort", effort)
					}
				}
			}
			body.Delete("thinking")
		}
	}
	if (t.Provider == "azure" || t.Provider == "azure_ai" || t.Provider == "openai") && ReasoningChatModel(t.Model) {
		if raw, ok := body.Get("max_tokens"); ok {
			body.Delete("max_tokens")
			if _, exists := body.Get("max_completion_tokens"); !exists {
				body.SetRaw("max_completion_tokens", raw)
			}
		}
		if body.GetString("reasoning_effort") != "none" {
			body.Delete("temperature")
		}
		for _, k := range []string{"presence_penalty", "frequency_penalty", "logit_bias", "stop"} {
			body.Delete(k)
		}
		if raw, ok := body.Get("messages"); ok {
			list, _ := Array(raw)
			for i, item := range list {
				if m, ok := Members(item); ok && m.GetString("role") == "system" {
					m.Set("role", "developer")
					list[i] = Marshal(m)
				}
			}
			body.Set("messages", list)
		}
	}
	if t.Provider == "openrouter" {
		if raw, ok := body.Get("thinking"); ok {
			if thinking, ok := Members(raw); ok {
				r := Object{}
				if thinking.GetString("type") == "enabled" {
					r.Set("enabled", true)
					if budget, ok := thinking.Get("budget_tokens"); ok {
						r.SetRaw("max_tokens", budget)
					}
				} else {
					r.Set("enabled", false)
				}
				body.Set("reasoning", r)
			}
			body.Delete("thinking")
		}
		if raw, ok := body.Get("reasoning_effort"); ok {
			r := Object{}
			if existing, ok := body.Get("reasoning"); ok {
				r, _ = Members(existing)
			}
			r.SetRaw("effort", raw)
			body.Set("reasoning", r)
			body.Delete("reasoning_effort")
		}
		if _, ok := body.Get("usage"); !ok {
			body.Set("usage", map[string]any{"include": true})
		}
	}
}

func TransformResponsesBody(body *Object, t Target) {
	if t.Provider != "azure" {
		return
	}
	model := strings.ReplaceAll(strings.ReplaceAll(t.Model, "responses/", ""), "o_series/", "")
	body.Set("model", model)
	if raw, ok := body.Get("input"); ok {
		if list, ok := Array(raw); ok {
			for i, item := range list {
				if o, ok := Members(item); ok && (o.GetString("type") == "reasoning" || o.GetString("type") == "message") {
					o.Delete("status")
					list[i] = Marshal(o)
				}
			}
			body.Set("input", list)
		}
	}
	if raw, ok := body.Get("tools"); ok {
		if list, ok := Array(raw); ok {
			for i, item := range list {
				if o, ok := Members(item); ok {
					if raw, ok := o.Get("function"); ok {
						if fn, ok := Members(raw); ok {
							o.Delete("function")
							for _, f := range fn {
								o.SetRaw(f.Key, f.Value)
							}
							list[i] = Marshal(o)
						}
					}
				}
			}
			body.Set("tools", list)
		}
	}
	body.Delete("context_management")
}

// StripAzureCacheScope removes only cache_control.scope, which Foundry does
// not accept. It retains the cache type and TTL, tools and thinking payloads.
// A body without a "scope" key is returned as is, and an edited body keeps
// its member order, numbers and string escapes.
func StripAzureCacheScope(data []byte) []byte {
	if !bytes.Contains(data, []byte(`"scope"`)) {
		return data
	}
	if out, changed := stripCacheScope(data); changed {
		return out
	}
	return data
}

// stripCacheScope returns raw without the scope member of any cache_control
// object, and whether it removed one. Values it does not change keep their
// bytes.
func stripCacheScope(raw json.RawMessage) (json.RawMessage, bool) {
	if obj, ok := Members(raw); ok {
		changed := false
		for i := range obj {
			f := &obj[i]
			if f.Key == "cache_control" {
				if cache, ok := Members(f.Value); ok && cache.Has("scope") {
					cache.Delete("scope")
					f.Value = Marshal(cache)
					changed = true
				}
			}
			if v, c := stripCacheScope(f.Value); c {
				f.Value, changed = v, true
			}
		}
		if !changed {
			return raw, false
		}
		return Marshal(obj), true
	}
	if list, ok := Array(raw); ok {
		changed := false
		for i, item := range list {
			if v, c := stripCacheScope(item); c {
				list[i], changed = v, true
			}
		}
		if !changed {
			return raw, false
		}
		return Marshal(list), true
	}
	return raw, false
}

func transformProviderMessages(body *Object, t Target) {
	if t.Provider != "azure_ai" && t.Provider != "openrouter" {
		return
	}
	raw, ok := body.Get("messages")
	if !ok {
		return
	}
	list, ok := Array(raw)
	if !ok {
		return
	}
	cacheSupported := false
	if t.Provider == "openrouter" {
		for _, name := range []string{"claude", "gemini", "minimax", "glm", "z-ai"} {
			if strings.Contains(strings.ToLower(t.Model), name) {
				cacheSupported = true
				break
			}
		}
	}
	for i, item := range list {
		m, ok := Members(item)
		if !ok {
			continue
		}
		content, _ := m.Get("content")
		if t.Provider == "azure_ai" {
			if parts, ok := Array(content); ok {
				var text strings.Builder
				media := false
				for _, part := range parts {
					p, ok := Members(part)
					if !ok {
						continue
					}
					typ := p.GetString("type")
					if typ == "image_url" || typ == "input_audio" || typ == "audio_url" {
						media = true
						break
					}
					text.WriteString(p.GetString("text"))
				}
				if !media && text.Len() > 0 {
					m.Set("content", text.String())
				}
			}
		} else if cacheSupported {
			if cache, exists := m.Get("cache_control"); exists {
				m.Delete("cache_control")
				if parts, ok := Array(content); ok {
					if len(parts) > 0 {
						if last, ok := Members(parts[len(parts)-1]); ok {
							last.SetRaw("cache_control", cache)
							parts[len(parts)-1] = Marshal(last)
							m.Set("content", parts)
						}
					}
				} else {
					m.Set("content", []Object{{F("type", "text"), FRaw("text", content), FRaw("cache_control", cache)}})
				}
			}
		}
		list[i] = Marshal(m)
	}
	body.Set("messages", list)
	if t.Provider == "openrouter" && !cacheSupported {
		for _, key := range []string{"messages", "tools"} {
			if raw, ok := body.Get(key); ok {
				body.SetRaw(key, removeProviderCache(raw))
			}
		}
	}
}

func removeProviderCache(raw json.RawMessage) json.RawMessage {
	if o, ok := Members(raw); ok {
		o.Delete("cache_control")
		for i := range o {
			o[i].Value = removeProviderCache(o[i].Value)
		}
		return Marshal(o)
	}
	if list, ok := Array(raw); ok {
		for i := range list {
			list[i] = removeProviderCache(list[i])
		}
		return Marshal(list)
	}
	return raw
}
