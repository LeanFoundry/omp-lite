package viaresponses

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
)

// ResponsesRequest translates the Chat Completions parameters, already merged
// from the deployment's defaults and the client body, into a Responses API
// body for model. Transport settings are not included in the result.
func ResponsesRequest(body []byte, model string, autoSummary bool) ([]byte, error) {
	params, err := openaicompat.ParseObject(body)
	if err != nil {
		return nil, err
	}
	messages, ok := openaicompat.Array(requestValue(params, "messages"))
	if !ok {
		return nil, fmt.Errorf("messages must be an array")
	}
	input := make([]json.RawMessage, 0, len(messages))
	instructions := ""
	for _, raw := range messages {
		msg, ok := openaicompat.Members(raw)
		if !ok {
			return nil, fmt.Errorf("message must be an object")
		}
		role := msg.GetString("role")
		content, exists := msg.Get("content")
		if !exists {
			content = json.RawMessage(`""`)
		}
		if role == "system" {
			if text, ok := systemText(content); ok {
				if instructions != "" {
					instructions += " "
				}
				instructions += text
				continue
			}
		}
		if role == "tool" {
			parts := []json.RawMessage{}
			if !openaicompat.IsNull(content) {
				parts, err = requestContent(content, "user")
				if err != nil {
					return nil, err
				}
			}
			input = append(input, openaicompat.Marshal(openaicompat.Object{
				openaicompat.F("type", "function_call_output"), openaicompat.F("call_id", requestValue(msg, "tool_call_id")), openaicompat.F("output", parts),
			}))
			continue
		}
		calls, _ := openaicompat.Array(requestValue(msg, "tool_calls"))
		if role == "assistant" && (len(calls) > 0 || !openaicompat.IsNull(content)) {
			reasoning, _ := openaicompat.Array(requestValue(msg, "reasoning_items"))
			for _, rawItem := range reasoning {
				item, ok := openaicompat.Members(rawItem)
				if !ok {
					return nil, fmt.Errorf("reasoning item must be an object")
				}
				id := requestValue(item, "id")
				if !openaicompat.Truthy(id) {
					id = openaicompat.Marshal("rs_" + openaicompat.NewMessageID())
				}
				summary := requestValue(item, "summary")
				if !openaicompat.Truthy(summary) {
					summary = json.RawMessage(`[]`)
				}
				r := openaicompat.Object{openaicompat.F("type", "reasoning"), openaicompat.F("id", id), openaicompat.F("summary", summary)}
				if encrypted := requestValue(item, "encrypted_content"); openaicompat.Truthy(encrypted) {
					r.SetRaw("encrypted_content", encrypted)
				}
				if content := requestValue(item, "content"); openaicompat.Truthy(content) {
					r.SetRaw("content", content)
				}
				input = append(input, openaicompat.Marshal(r))
			}
		}
		if role == "assistant" && len(calls) > 0 {
			for _, rawCall := range calls {
				call, _ := openaicompat.Members(rawCall)
				fn, ok := openaicompat.Members(requestValue(call, "function"))
				if !ok || len(fn) == 0 {
					return nil, fmt.Errorf("tool call not supported: %s", rawCall)
				}
				if !call.Has("id") {
					return nil, fmt.Errorf("tool call is missing id")
				}
				item := openaicompat.Object{openaicompat.F("type", "function_call"), openaicompat.F("call_id", requestValue(call, "id"))}
				for _, key := range []string{"name", "arguments"} {
					if v, ok := fn.Get(key); ok {
						item.SetRaw(key, v)
					}
				}
				input = append(input, openaicompat.Marshal(item))
			}
			continue
		}
		if openaicompat.IsNull(content) && role != "system" {
			continue
		}
		parts, err := requestContent(content, role)
		if err != nil {
			return nil, err
		}
		input = append(input, openaicompat.Marshal(openaicompat.Object{openaicompat.F("type", "message"), openaicompat.F("role", requestValue(msg, "role")), openaicompat.F("content", parts)}))
	}

	// Members of the client's extra_body that are Responses parameters are
	// promoted; the others are dropped.
	if extra, ok := openaicompat.Members(requestValue(params, "extra_body")); ok {
		for _, f := range extra {
			if responseRequestParam(f.Key) || f.Key == "reasoning_effort" {
				params.SetRaw(f.Key, f.Value)
			}
		}
	}
	out := openaicompat.Object{openaicompat.F("model", model), openaicompat.F("input", input)}
	if instructions != "" {
		out.Set("instructions", instructions)
	}
	var webOptions json.RawMessage
	for _, f := range params {
		if openaicompat.IsNull(f.Value) {
			continue
		}
		switch f.Key {
		case "max_tokens", "max_completion_tokens":
			out.SetRaw("max_output_tokens", f.Value)
		case "tools":
			tools, err := requestTools(f.Value)
			if err != nil {
				return nil, err
			}
			out.Set("tools", tools)
		case "response_format":
			format, _ := openaicompat.Members(f.Value)
			switch format.GetString("type") {
			case "json_schema":
				schema, _ := openaicompat.Members(requestValue(format, "json_schema"))
				flat := openaicompat.Object{openaicompat.F("type", "json_schema"), openaicompat.F("name", "response_schema"), openaicompat.F("schema", openaicompat.Object{}), openaicompat.F("strict", false)}
				for _, key := range []string{"name", "schema", "strict"} {
					if v, ok := schema.Get(key); ok {
						flat.SetRaw(key, v)
					}
				}
				out.Set("text", openaicompat.Object{openaicompat.F("format", flat)})
			case "json_object", "text":
				out.Set("text", openaicompat.Object{openaicompat.F("format", openaicompat.Object{openaicompat.F("type", format.GetString("type"))})})
			}
		case "reasoning_effort":
			if openaicompat.Kind(f.Value) == "object" {
				out.SetRaw("reasoning", f.Value)
			} else {
				effort, _ := openaicompat.String(f.Value)
				switch effort {
				case "none", "minimal", "low", "medium", "high", "xhigh", "max":
					r := openaicompat.Object{openaicompat.F("effort", effort)}
					if autoSummary {
						r.Set("summary", "detailed")
					}
					out.Set("reasoning", r)
				default:
					out.Delete("reasoning")
				}
			}
		case "web_search_options":
			// Added after the loop, so the tools key cannot replace it.
			webOptions = f.Value
		default:
			if responseRequestParam(f.Key) {
				out.SetRaw(f.Key, f.Value)
			}
		}
	}
	if webOptions != nil {
		tools, _ := openaicompat.Array(requestValue(out, "tools"))
		web := openaicompat.Object{openaicompat.F("type", "web_search")}
		options, _ := openaicompat.Members(webOptions)
		for _, option := range options {
			if option.Key == "user_location" {
				option.Value = flatLocation(option.Value)
			}
			web.SetRaw(option.Key, option.Value)
		}
		out.Set("tools", append(tools, openaicompat.Marshal(web)))
		forceSearchChoice(&out, tools)
	}
	openaicompat.FlattenFunctionToolChoice(&out)
	if instructions != "" {
		out.Set("instructions", instructions)
	}
	// Chat stream_options carries include_usage, which the Responses API has
	// no field for; only include_obfuscation is forwarded.
	if options, ok := openaicompat.Members(requestValue(out, "stream_options")); ok {
		if v, has := options.Get("include_obfuscation"); has && !openaicompat.IsNull(v) {
			out.Set("stream_options", openaicompat.Object{openaicompat.FRaw("include_obfuscation", v)})
		} else {
			out.Delete("stream_options")
		}
	}
	if user, ok := openaicompat.String(requestValue(out, "user")); ok {
		out.Set("user", openaicompat.Truncate(user, 64))
	}
	return out.MarshalJSON()
}

func responseRequestParam(key string) bool {
	switch key {
	case "include", "instructions", "max_output_tokens", "metadata", "parallel_tool_calls", "reasoning", "store", "background", "stream", "temperature", "text", "tool_choice", "tools", "top_p", "truncation", "user", "service_tier", "safety_identifier", "max_tool_calls", "prompt_cache_key", "prompt_cache_retention", "stream_options", "top_logprobs", "partial_images", "context_management":
		return true
	}
	return false
}

// flatLocation turns the chat web_search_options user_location,
// {"type":"approximate","approximate":{"city":...}}, into the flat form the
// Responses web_search tool takes, {"type":"approximate","city":...}. A value
// that is not in the chat form is returned as sent.
func flatLocation(raw json.RawMessage) json.RawMessage {
	loc, ok := openaicompat.Members(raw)
	if !ok {
		return raw
	}
	approxRaw, has := loc.Get("approximate")
	if !has {
		return raw
	}
	approx, ok := openaicompat.Members(approxRaw)
	if !ok {
		return raw
	}
	flat := openaicompat.Object{}
	for _, f := range loc {
		if f.Key != "approximate" {
			flat = append(flat, f)
		}
	}
	for _, f := range approx {
		flat.SetRaw(f.Key, f.Value)
	}
	return openaicompat.Marshal(flat)
}

// systemText is the text of a system message whose content is a string or a
// list of text parts (strings or {"type":"text"} parts), the parts joined with
// a space. Other content (an image) is not text, and the message stays an
// input item.
func systemText(content json.RawMessage) (string, bool) {
	if text, ok := openaicompat.String(content); ok {
		return text, true
	}
	parts, ok := openaicompat.Array(content)
	if !ok || len(parts) == 0 {
		return "", false
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if text, ok := openaicompat.String(part); ok {
			texts = append(texts, text)
			continue
		}
		obj, ok := openaicompat.Members(part)
		if !ok || obj.GetString("type") != "text" {
			return "", false
		}
		text, ok := openaicompat.String(requestValue(obj, "text"))
		if !ok {
			return "", false
		}
		texts = append(texts, text)
	}
	return strings.Join(texts, " "), true
}

func requestValue(obj openaicompat.Object, key string) json.RawMessage {
	v, ok := obj.Get(key)
	if !ok {
		return json.RawMessage(`null`)
	}
	return v
}

func requestContent(raw json.RawMessage, role string) ([]json.RawMessage, error) {
	textType := "input_text"
	if role == "assistant" {
		textType = "output_text"
	}
	text := func(value json.RawMessage) json.RawMessage {
		return openaicompat.Marshal(openaicompat.Object{openaicompat.F("type", textType), openaicompat.F("text", value)})
	}
	if openaicompat.IsNull(raw) {
		return []json.RawMessage{text(json.RawMessage(`""`))}, nil
	}
	if openaicompat.Kind(raw) == "string" {
		return []json.RawMessage{text(raw)}, nil
	}
	parts, list := openaicompat.Array(raw)
	if !list {
		s, err := openaicompat.Str(raw)
		return []json.RawMessage{text(openaicompat.Marshal(s))}, err
	}
	out := make([]json.RawMessage, 0, len(parts))
	for _, part := range parts {
		if openaicompat.Kind(part) == "string" {
			out = append(out, text(part))
			continue
		}
		obj, ok := openaicompat.Members(part)
		if !ok {
			continue
		}
		switch obj.GetString("type") {
		case "text":
			v, ok := obj.Get("text")
			if !ok {
				v = json.RawMessage(`""`)
			}
			out = append(out, text(v))
		case "image_url":
			image := requestValue(obj, "image_url")
			url, isString := openaicompat.String(image)
			detail := json.RawMessage(`"auto"`)
			if !isString {
				imageObj, _ := openaicompat.Members(image)
				url, isString = openaicompat.String(requestValue(imageObj, "url"))
				if v := requestValue(imageObj, "detail"); openaicompat.Truthy(v) {
					detail = v
				}
			}
			if !isString {
				return nil, fmt.Errorf("invalid image URL: %s", image)
			}
			out = append(out, openaicompat.Marshal(openaicompat.Object{openaicompat.F("type", "input_image"), openaicompat.F("image_url", url), openaicompat.F("detail", detail)}))
		case "file":
			file, _ := openaicompat.Members(requestValue(obj, "file"))
			item := openaicompat.Object{openaicompat.F("type", "input_file")}
			for _, key := range []string{"file_id", "file_data", "filename"} {
				if v, ok := file.Get(key); ok {
					item.SetRaw(key, v)
				}
			}
			out = append(out, openaicompat.Marshal(item))
		case "", "image", "input_text", "input_image", "output_text", "refusal", "input_file", "computer_screenshot", "summary_text":
			// A part that already has a Responses type is kept as is.
			out = append(out, part)
		default:
			v, ok := obj.Get("text")
			if !ok {
				v = part
			}
			s, err := openaicompat.Str(v)
			if err != nil {
				return nil, err
			}
			out = append(out, text(openaicompat.Marshal(s)))
		}
	}
	return out, nil
}

func requestTools(raw json.RawMessage) ([]json.RawMessage, error) {
	tools, ok := openaicompat.Array(raw)
	if !ok {
		return nil, fmt.Errorf("tools must be an array")
	}
	out := make([]json.RawMessage, 0, len(tools))
	for _, rawTool := range tools {
		tool, ok := openaicompat.Members(rawTool)
		if !ok {
			return nil, fmt.Errorf("tool must be an object")
		}
		if tool.GetString("type") != "function" {
			out = append(out, rawTool)
			continue
		}
		fn, ok := openaicompat.Members(requestValue(tool, "function"))
		if !ok || !fn.Has("name") {
			return nil, fmt.Errorf("function tool is missing name")
		}
		out = append(out, openaicompat.Marshal(openaicompat.Object{
			openaicompat.F("name", requestValue(fn, "name")), openaicompat.F("parameters", requestValue(fn, "parameters")), openaicompat.F("strict", requestValue(fn, "strict")), openaicompat.F("type", "function"), openaicompat.F("description", requestValue(fn, "description")),
		}))
	}
	return out, nil
}

// forceSearchChoice turns a tool_choice that names the function web_search
// into the Responses way to force the search, {"type":"web_search"}, unless
// the request's own tools define a function of that name. A Responses client
// that forced the search reaches this adapter through chat in that form.
func forceSearchChoice(out *openaicompat.Object, tools []json.RawMessage) {
	choice, ok := openaicompat.Members(requestValue(*out, "tool_choice"))
	if !ok {
		return
	}
	nameOf := func(o openaicompat.Object) string {
		fn, _ := openaicompat.Members(requestValue(o, "function"))
		return fn.GetString("name")
	}
	if choice.GetString("type") != "function" || nameOf(choice) != "web_search" {
		return
	}
	for _, t := range tools {
		tool, _ := openaicompat.Members(t)
		if nameOf(tool) == "web_search" || tool.GetString("name") == "web_search" && tool.GetString("type") == "function" {
			return
		}
	}
	out.Set("tool_choice", openaicompat.Object{openaicompat.F("type", "web_search")})
}
