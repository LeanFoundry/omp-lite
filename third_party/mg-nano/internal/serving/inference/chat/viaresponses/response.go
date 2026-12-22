package viaresponses

import (
	"encoding/json"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// ResponseJSON converts a provider Responses object into a Chat Completions
// response for the client. The chat response has its own id, created time and
// the public model name, not the provider's.
//
// One Responses output is one chat choice: the text of every message, the
// reasoning and the tool calls all land in choice 0, as the stream bridge
// emits them. A response that carries an error, or no message and no tool
// call, is a failed attempt.
func ResponseJSON(body []byte, model, id string, created int64) ([]byte, error) {
	r, err := openaicompat.ParseObject(body)
	if err != nil {
		return nil, openaicompat.MidStreamError("upstream returned a body that is not a Responses object")
	}
	if e := responseRaw(r, "error"); !openaicompat.IsNull(e) {
		return nil, openaicompat.MidStreamError("Responses API returned an error: " + string(e))
	}
	items, _ := openaicompat.Array(responseRaw(r, "output"))
	tools := []openaicompat.Object{}
	var (
		hasText     bool
		role        string
		text        strings.Builder
		annotations []json.RawMessage
		reasoning   []openaicompat.Object
		summaries   []string
	)
	for _, raw := range items {
		item, ok := openaicompat.Members(raw)
		if !ok {
			continue
		}
		switch item.GetString("type") {
		case "reasoning":
			pending := responseReasoning(item)
			summary, _ := openaicompat.Array(responseRaw(pending, "summary"))
			if len(summary) == 0 {
				summary, _ = openaicompat.Array(responseRaw(pending, "content"))
			}
			texts := []string{}
			for _, s := range summary {
				o, _ := openaicompat.Members(s)
				if t := o.GetString("text"); t != "" {
					texts = append(texts, t)
				}
			}
			reasoning = append(reasoning, pending)
			if joined := strings.Join(texts, " "); joined != "" {
				summaries = append(summaries, joined)
			}
		case "message":
			content, _ := openaicompat.Array(responseRaw(item, "content"))
			for _, rawContent := range content {
				part, _ := openaicompat.Members(rawContent)
				if !hasText {
					role = item.GetString("role")
					if role == "" {
						role = "assistant"
					}
				}
				hasText = true
				// A refusal part has no text field and adds nothing.
				text.WriteString(part.GetString("text"))
				if a := responseRaw(part, "annotations"); openaicompat.Truthy(a) {
					list, _ := openaicompat.Array(a)
					annotations = append(annotations, list...)
				}
			}
		case "function_call", "apply_patch_call":
			tool, err := responseTool(item, len(tools))
			if err != nil {
				return nil, err
			}
			tools = append(tools, tool)
		}
	}
	if !hasText && len(tools) == 0 {
		incomplete, _ := openaicompat.Members(responseRaw(r, "incomplete_details"))
		if reason := incomplete.GetString("reason"); reason != "" {
			return nil, openaicompat.MidStreamError(model + " unable to complete request: " + reason)
		}
		return nil, openaicompat.MidStreamError("Responses API returned no message and no tool call")
	}
	if !hasText {
		role = "assistant"
	}
	var content any
	if hasText {
		content = text.String()
	}
	m := openaicompat.Object{openaicompat.F("role", role), openaicompat.F("content", content)}
	if len(reasoning) != 0 {
		m.Set("reasoning_content", strings.Join(summaries, " "))
		m.Set("reasoning_items", reasoning)
	}
	if len(annotations) != 0 {
		m.SetRaw("annotations", openaicompat.Marshal(annotations))
	}
	finish := "stop"
	if len(tools) != 0 {
		m.Set("tool_calls", tools)
		finish = "tool_calls"
	}
	choices := []openaicompat.Object{{openaicompat.F("finish_reason", finish), openaicompat.F("index", 0), openaicompat.F("message", m)}}
	usage, _ := openaicompat.ResponsesUsage(responseRaw(r, "usage"))
	out := openaicompat.Object{openaicompat.F("id", id), openaicompat.F("created", created), openaicompat.F("model", model), openaicompat.F("object", "chat.completion"), openaicompat.F("choices", choices), openaicompat.F("usage", usageObject(usage))}
	return out.MarshalJSON()
}

func responseRaw(o openaicompat.Object, key string) json.RawMessage {
	r, ok := o.Get(key)
	if !ok {
		return json.RawMessage("null")
	}
	return r
}

func responseReasoning(item openaicompat.Object) openaicompat.Object {
	summary := []openaicompat.Object{}
	parts, _ := openaicompat.Array(responseRaw(item, "summary"))
	for _, raw := range parts {
		s, ok := openaicompat.Members(raw)
		if !ok {
			continue
		}
		typ := s.GetString("type")
		if typ == "" {
			typ = "summary_text"
		}
		summary = append(summary, openaicompat.Object{openaicompat.F("type", typ), openaicompat.F("text", s.GetString("text"))})
	}
	out := openaicompat.Object{openaicompat.F("id", item.GetString("id")), openaicompat.F("type", "reasoning"), openaicompat.FRaw("encrypted_content", responseRaw(item, "encrypted_content")), openaicompat.F("summary", summary)}
	if content := responseRaw(item, "content"); openaicompat.Truthy(content) {
		out.SetRaw("content", content)
	}
	return out
}

// responseTool renders a function call output item as a chat tool call.
// Function calls all carry index 0, as the stream bridge does; an apply_patch
// call takes its position among the tool calls.
func responseTool(item openaicompat.Object, index int) (openaicompat.Object, error) {
	name, args := item.GetString("name"), item.GetString("arguments")
	if item.GetString("type") == "apply_patch_call" {
		name = "apply_patch"
		var err error
		args, err = openaicompat.CompactJSON(responseRaw(item, "operation"))
		if err != nil {
			return nil, openaicompat.MidStreamError("apply_patch_call operation is not valid JSON")
		}
	} else {
		index = 0
	}
	fn := openaicompat.Object{openaicompat.F("name", name), openaicompat.F("arguments", args)}
	tool := openaicompat.Object{openaicompat.F("id", item.GetString("call_id")), openaicompat.F("function", fn), openaicompat.F("type", "function"), openaicompat.F("index", index)}
	if p := responseRaw(item, "provider_specific_fields"); openaicompat.Truthy(p) {
		if _, ok := openaicompat.Members(p); ok {
			fn.SetRaw("provider_specific_fields", p)
			tool.Set("function", fn)
			tool.SetRaw("provider_specific_fields", p)
		}
	}
	return tool, nil
}

// usageObject is the OpenAI chat usage object for u: prompt_tokens counts the
// uncached input and the cache classes, completion_tokens the output and the
// reasoning tokens.
func usageObject(u stream.Usage) openaicompat.Object {
	return openaicompat.Object{
		openaicompat.F("prompt_tokens", u.Prompt()),
		openaicompat.F("completion_tokens", u.Completion()),
		openaicompat.F("total_tokens", u.Total()),
		openaicompat.F("prompt_tokens_details", openaicompat.Object{openaicompat.F("cached_tokens", u.CacheRead)}),
		openaicompat.F("completion_tokens_details", openaicompat.Object{openaicompat.F("reasoning_tokens", u.Reasoning)}),
	}
}
