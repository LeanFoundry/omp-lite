package native

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// openAIParams are the request parameters the Chat Completions protocol
// defines (plus thinking and context_management, which only some providers
// accept). A client parameter that is not in this set is passed to the
// provider unchanged; one that is in it is checked against supported.
var openAIParams = setOf(
	"functions", "function_call", "temperature", "top_p", "n", "stream", "stream_options", "stop",
	"max_tokens", "max_completion_tokens", "modalities", "prediction", "audio", "presence_penalty",
	"frequency_penalty", "logit_bias", "user", "response_format", "seed", "tools", "tool_choice",
	"logprobs", "top_logprobs", "parallel_tool_calls", "reasoning_effort", "verbosity",
	"web_search_options", "service_tier", "safety_identifier", "prompt_cache_key",
	"prompt_cache_retention", "store", "metadata", "thinking", "context_management",
)

// gatewayParams are body members the gateway reads for itself and never
// forwards: metadata carries the request's tags.
var gatewayParams = setOf("metadata")

// thinkingProviders accept the thinking parameter; every other provider
// rejects it (or, with drop_unsupported_params, loses it).
var thinkingProviders = setOf("deepseek", "hosted_vllm", "azure", "azure_ai", "openrouter")

// providerSupports reports whether provider accepts the OpenAI parameter key.
func providerSupports(provider, key string) bool {
	switch key {
	case "thinking":
		return thinkingProviders[provider]
	case "context_management":
		return false
	}
	return true
}

// acceptsAnthropicFields reports the providers that understand cache_control
// breakpoints and thinking_blocks; the others do not accept those members.
func acceptsAnthropicFields(provider string) bool {
	return provider == "azure_ai" || provider == "openrouter"
}

func setOf(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// CheckRequest returns the client error for a request this deployment
// cannot serve as sent: messages that are not a list of objects, or an
// OpenAI parameter the provider does not accept while dropUnsupported is
// off. dropUnsupported is the gateway's drop_unsupported_params setting or
// the deployment's; the adapter itself always drops what the provider does
// not accept, so a request that passes this check is sent without it.
func CheckRequest(dropUnsupported bool, dep *settings.Deployment, obj map[string]any) *adapter.ProviderError {
	if dep == nil {
		return openaicompat.RequestError("no deployment")
	}
	msgs, ok := obj["messages"]
	if !ok {
		return openaicompat.ParamError("messages", "messages is required")
	}
	list, ok := msgs.([]any)
	if !ok {
		return openaicompat.ParamError("messages", "messages must be a list")
	}
	for _, item := range list {
		if _, ok := item.(map[string]any); !ok {
			return openaicompat.ParamError("messages", "every message must be an object")
		}
	}
	if dropUnsupported {
		return nil
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if obj[k] != nil && openAIParams[k] && !gatewayParams[k] && !providerSupports(dep.Provider, k) {
			return openaicompat.ParamError(k, "parameter "+k+" is not supported by provider "+dep.Provider+
				"; remove it or enable drop_unsupported_params")
		}
	}
	return nil
}

// providerRequest is the body sent to the provider.
type providerRequest struct {
	body []byte
	// includeUsage is the client's stream_options.include_usage.
	includeUsage bool
	// searches is the number of web searches the provider runs for the
	// request (openaicompat.ChatSearches).
	searches int
}

// buildRequest maps the merged request (client body over deployment
// defaults) to the provider body: the upstream model, the messages, then
// every other member in the client's order. Null members, the gateway's own
// parameters, connection options and parameters the provider does not accept
// are left out. A stream always asks for usage so accounting sees the
// provider's counts; the client's own include_usage decides whether the
// usage chunk reaches it.
func buildRequest(kwargs openaicompat.Object, target openaicompat.Target, req *adapter.Request) (providerRequest, error) {
	var pr providerRequest
	msgRaw, _ := kwargs.Get("messages")
	messages, err := fixMessages(msgRaw, target.Provider)
	if err != nil {
		return pr, err
	}
	body := openaicompat.Object{openaicompat.F("model", target.Model), openaicompat.FRaw("messages", messages)}
	if req.Stream {
		body = append(body, openaicompat.F("stream", true))
	}
	var streamOptions openaicompat.Object
	for _, f := range kwargs {
		switch {
		case f.Key == "messages" || f.Key == "stream" || gatewayParams[f.Key] || openaicompat.ConnectionParams[f.Key]:
			continue
		case openaicompat.IsNull(f.Value):
			continue
		case openAIParams[f.Key] && !providerSupports(target.Provider, f.Key):
			continue
		case f.Key == "stream_options":
			streamOptions, _ = openaicompat.Members(f.Value)
			inc, _ := streamOptions.Get("include_usage")
			pr.includeUsage = openaicompat.Truthy(inc)
			continue
		case f.Key == "tools":
			f.Value = fixTools(f.Value, target.Provider)
		}
		body = append(body, f)
	}
	if req.Stream {
		streamOptions.Set("include_usage", true)
		body.Set("stream_options", streamOptions)
	}
	dropSearchChoice(&body)
	openaicompat.MergeExtraBody(&body, target.ExtraBody)
	openaicompat.TransformChatBody(&body, target)
	openaicompat.DropParams(&body, target)
	data, err := body.MarshalJSON()
	if err != nil {
		return pr, err
	}
	pr.body = data
	pr.searches = openaicompat.ChatSearches(target.Provider, target.Model, body.Has("web_search_options"))
	return pr, nil
}

// fixMessages prepares the messages for the provider: a missing or empty
// role becomes "assistant", null members are removed, and members the
// provider does not know are removed (cache_control and thinking_blocks
// unless the provider uses them). openai and azure also get their user
// content parts normalized, and deepseek takes text parts as one string.
func fixMessages(raw json.RawMessage, provider string) (json.RawMessage, error) {
	list, ok := openaicompat.Array(raw)
	if !ok {
		return nil, errors.New("messages is not a list")
	}
	out := make([]json.RawMessage, 0, len(list))
	for _, item := range list {
		m, ok := openaicompat.Members(item)
		if !ok {
			return nil, errors.New("a message is not an object")
		}
		fixed := make(openaicompat.Object, 0, len(m)+1)
		hasRole := false
		for _, f := range m {
			if f.Key == "role" {
				hasRole = true
				if !openaicompat.Truthy(f.Value) {
					f.Value = openaicompat.Marshal("assistant")
				}
			}
			if openaicompat.IsNull(f.Value) || (f.Key == "thinking_blocks" && !acceptsAnthropicFields(provider)) {
				continue
			}
			fixed = append(fixed, f)
		}
		if !hasRole {
			fixed = append(fixed, openaicompat.F("role", "assistant"))
		}
		if provider == "openai" || provider == "azure" {
			if fixed.GetString("role") == "user" {
				fixUserContent(&fixed)
			}
		}
		if !acceptsAnthropicFields(provider) {
			fixed = dropKey(fixed, "cache_control")
		}
		if provider == "deepseek" {
			var parts []any
			if c, has := fixed.Get("content"); has && openaicompat.Kind(c) == "array" && json.Unmarshal(c, &parts) == nil {
				if text, ok := joinText(parts); ok && text != "" {
					fixed.Set("content", text)
				}
			}
		}
		data, _ := fixed.MarshalJSON()
		out = append(out, data)
	}
	return openaicompat.Marshal(out), nil
}

// joinText joins the text of content parts. It fails when a part is not an
// object or its text is not a string, which leaves the parts as sent.
func joinText(parts []any) (string, bool) {
	var b strings.Builder
	for _, p := range parts {
		part, ok := p.(map[string]any)
		if !ok {
			return "", false
		}
		switch t := part["text"].(type) {
		case nil:
		case string:
			b.WriteString(t)
		default:
			return "", false
		}
	}
	return b.String(), true
}

// fixUserContent normalizes user content parts for OpenAI: a string
// image_url becomes {"url": s}, "format" is removed from image_url and file
// objects, and file_data without a filename gets filename "my_file.pdf".
func fixUserContent(m *openaicompat.Object) {
	raw, _ := m.Get("content")
	parts, ok := openaicompat.Array(raw)
	if !ok {
		return
	}
	for i, p := range parts {
		part, ok := openaicompat.Members(p)
		if !ok {
			continue
		}
		switch part.GetString("type") {
		case "image_url":
			img, _ := part.Get("image_url")
			if s, isStr := openaicompat.String(img); isStr {
				part.Set("image_url", openaicompat.Object{openaicompat.F("url", s)})
			} else if o, isObj := openaicompat.Members(img); isObj && o.Has("format") {
				o.Delete("format")
				part.Set("image_url", o)
			}
		case "file":
			fr, _ := part.Get("file")
			if o, isObj := openaicompat.Members(fr); isObj {
				o.Delete("format")
				fd, _ := o.Get("file_data")
				fn, _ := o.Get("filename")
				if !openaicompat.IsNull(fd) && openaicompat.IsNull(fn) {
					o.Set("filename", "my_file.pdf")
				}
				part.Set("file", o)
			}
		}
		parts[i], _ = part.MarshalJSON()
	}
	m.Set("content", parts)
}

// fixTools removes input_examples from each tool and its function (no
// provider here accepts them) and cache_control at any depth unless the
// provider uses it. For hosted_vllm it also removes every
// additionalProperties key whose value is false and every strict key, at
// any depth.
func fixTools(raw json.RawMessage, provider string) json.RawMessage {
	list, ok := openaicompat.Array(raw)
	if !ok {
		return raw
	}
	out := make([]json.RawMessage, len(list))
	for i, item := range list {
		tool, ok := openaicompat.Members(item)
		if !ok {
			out[i] = item
			continue
		}
		tool.Delete("input_examples")
		if fr, has := tool.Get("function"); has {
			if fn, isObj := openaicompat.Members(fr); isObj {
				fn.Delete("input_examples")
				tool.Set("function", fn)
			}
		}
		if !acceptsAnthropicFields(provider) {
			tool = dropKey(tool, "cache_control")
		}
		if provider == "hosted_vllm" {
			tool = dropKey(dropFalseKey(tool, "additionalProperties"), "strict")
		}
		out[i], _ = tool.MarshalJSON()
	}
	return openaicompat.Marshal(out)
}

// dropKey removes key from o and from every nested object.
func dropKey(o openaicompat.Object, key string) openaicompat.Object {
	out := make(openaicompat.Object, 0, len(o))
	for _, f := range o {
		if f.Key == key {
			continue
		}
		f.Value = dropKeyRaw(f.Value, key)
		out = append(out, f)
	}
	return out
}

// dropFalseKey removes key from o and from every nested object where its
// value is false.
func dropFalseKey(o openaicompat.Object, key string) openaicompat.Object {
	out := make(openaicompat.Object, 0, len(o))
	for _, f := range o {
		if f.Key == key && bytes.Equal(bytes.TrimSpace(f.Value), []byte("false")) {
			continue
		}
		f.Value = mapObjects(f.Value, func(c openaicompat.Object) openaicompat.Object { return dropFalseKey(c, key) })
		out = append(out, f)
	}
	return out
}

// mapObjects applies fn to the objects directly in raw: raw itself or the
// items of an array, recursively through nested arrays.
func mapObjects(raw json.RawMessage, fn func(openaicompat.Object) openaicompat.Object) json.RawMessage {
	if o, ok := openaicompat.Members(raw); ok {
		data, _ := fn(o).MarshalJSON()
		return data
	}
	if list, ok := openaicompat.Array(raw); ok {
		out := make([]json.RawMessage, len(list))
		for i, item := range list {
			out[i] = mapObjects(item, fn)
		}
		return openaicompat.Marshal(out)
	}
	return raw
}

func dropKeyRaw(raw json.RawMessage, key string) json.RawMessage {
	return mapObjects(raw, func(o openaicompat.Object) openaicompat.Object { return dropKey(o, key) })
}

// dropSearchChoice removes a tool_choice that forces the function web_search
// when the request asks for the provider's own search (web_search_options)
// and defines no function of that name. A Responses client forcing the search
// reaches this adapter that way; the provider searches on its own, and would
// refuse a choice that names a function it has not been given.
func dropSearchChoice(body *openaicompat.Object) {
	if !body.Has("web_search_options") {
		return
	}
	choiceRaw, ok := body.Get("tool_choice")
	if !ok {
		return
	}
	choice, ok := openaicompat.Members(choiceRaw)
	if !ok {
		return
	}
	fnRaw, _ := choice.Get("function")
	fn, _ := openaicompat.Members(fnRaw)
	if fn.GetString("name") != "web_search" {
		return
	}
	toolsRaw, _ := body.Get("tools")
	tools, _ := openaicompat.Array(toolsRaw)
	for _, t := range tools {
		tool, _ := openaicompat.Members(t)
		fnRaw, _ := tool.Get("function")
		fn, _ := openaicompat.Members(fnRaw)
		if fn.GetString("name") == "web_search" {
			return
		}
	}
	body.Delete("tool_choice")
}
