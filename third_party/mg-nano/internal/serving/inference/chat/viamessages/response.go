package viamessages

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// finishReasons maps Anthropic stop reasons to Chat Completions finish
// reasons. pause_turn means the server tool loop (web search) stopped at its
// iteration limit with the turn unfinished; a chat client cannot send the
// server tool blocks back to continue it, so it sees a truncated answer
// (length) rather than a complete one.
var finishReasons = map[string]string{
	"end_turn": "stop", "stop_sequence": "stop", "pause_turn": "length",
	"max_tokens": "length", "tool_use": "tool_calls", "refusal": "content_filter",
}

func mapFinish(reason string) string {
	if f, ok := finishReasons[reason]; ok {
		return f
	}
	return reason
}

// usageObject is the OpenAI usage object for u: prompt_tokens is the prompt
// size including cache reads and writes, cached_tokens the cache reads and
// cache_write_tokens (OpenRouter's name) the cache writes.
// Anthropic bills thinking as output, so reasoning_tokens is 0.
func usageObject(u stream.Usage) openaicompat.Object {
	return openaicompat.Object{
		openaicompat.F("prompt_tokens", u.Prompt()),
		openaicompat.F("completion_tokens", u.Completion()),
		openaicompat.F("total_tokens", u.Total()),
		openaicompat.F("prompt_tokens_details", openaicompat.Object{openaicompat.F("cached_tokens", u.CacheRead), openaicompat.F("cache_write_tokens", u.CacheWrite5m+u.CacheWrite1h)}),
		openaicompat.F("completion_tokens_details", openaicompat.Object{openaicompat.F("reasoning_tokens", u.Reasoning)}),
	}
}

// Translated is a translated non-streaming response.
type Translated struct {
	// Body is the Chat Completions body.
	Body []byte
	// Usage is the usage in token classes.
	Usage stream.Usage
	// Model is the provider response's "model".
	Model string
}

// TranslateJSON converts an Anthropic Messages response into a Chat
// Completions response. model is the name the client asked for; id and
// created are the response's. A body carrying "error" is returned as a
// provider error.
func TranslateJSON(data []byte, model, id string, created int64, jsonMode bool) (*Translated, error) {
	resp, err := openaicompat.ParseObject(data)
	if err != nil {
		return nil, err
	}
	if e, has := resp.Get("error"); has && !openaicompat.IsNull(e) {
		return nil, bodyError(errorMessage(e))
	}
	contentRaw, _ := resp.Get("content")
	blocks, ok := openaicompat.Array(contentRaw)
	if !ok {
		return nil, errors.New("anthropic response without a content list")
	}
	var text strings.Builder
	var toolCalls []openaicompat.Object
	var thinking []json.RawMessage
	var reasoning strings.Builder
	for _, raw := range blocks {
		b, isObj := openaicompat.Members(raw)
		if !isObj {
			return nil, errors.New("anthropic content block is not an object")
		}
		switch b.GetString("type") {
		case "text":
			text.WriteString(b.GetString("text"))
		case "server_tool_use", "web_search_tool_result":
			// Tool runs Anthropic did itself: the client has nothing to
			// answer, so they are not tool calls.
		case "tool_use":
			input, _ := b.Get("input")
			if openaicompat.IsNull(input) {
				input = json.RawMessage("{}")
			}
			toolCalls = append(toolCalls, openaicompat.Object{
				openaicompat.F("index", len(toolCalls)),
				openaicompat.F("function", openaicompat.Object{openaicompat.F("arguments", string(normalize(input))), openaicompat.F("name", b.GetString("name"))}),
				openaicompat.F("id", b.GetString("id")),
				openaicompat.F("type", "function"),
			})
		case "thinking", "redacted_thinking":
			thinking = append(thinking, normalize(raw))
			reasoning.WriteString(b.GetString("thinking"))
		}
	}

	var usage stream.Usage
	if u, has := resp.Get("usage"); has {
		if parsed, ok := stream.AnthropicUsage(u); ok {
			usage = parsed
		}
	}
	finish := mapFinish(resp.GetString("stop_reason"))

	var message openaicompat.Object
	if jsonMode && len(toolCalls) == 1 && jsonToolArgs(toolCalls[0]) != nil {
		message = openaicompat.Object{openaicompat.F("content", *jsonToolArgs(toolCalls[0])), openaicompat.F("role", "assistant")}
		finish = "stop"
	} else {
		message = openaicompat.Object{openaicompat.F("role", "assistant")}
		if text.Len() > 0 {
			message.Set("content", text.String())
		} else {
			message.Set("content", nil)
		}
		if len(toolCalls) > 0 {
			message.Set("tool_calls", toolCalls)
		}
		if thinking != nil {
			message.Set("reasoning_content", reasoning.String())
			message.Set("thinking_blocks", thinking)
		}
	}

	choice := openaicompat.Object{openaicompat.F("finish_reason", finish), openaicompat.F("index", 0), openaicompat.F("message", message)}
	body := openaicompat.Object{
		openaicompat.F("id", id), openaicompat.F("created", created), openaicompat.F("model", model),
		openaicompat.F("object", "chat.completion"), openaicompat.F("choices", []openaicompat.Object{choice}),
		openaicompat.F("usage", usageObject(usage)),
	}
	out, _ := body.MarshalJSON()
	return &Translated{Body: out, Model: resp.GetString("model"), Usage: usage}, nil
}

// jsonToolArgs returns the arguments of the json_tool_call tool as message
// text: the "values" member when present, else the whole input. It returns
// nil for any other tool.
func jsonToolArgs(call openaicompat.Object) *string {
	fn, _ := openaicompat.Members(mustGet(call, "function"))
	if fn.GetString("name") != jsonToolName {
		return nil
	}
	s := convertJSONArgs(fn.GetString("arguments"))
	return &s
}

func convertJSONArgs(args string) string {
	raw := json.RawMessage(args)
	if !json.Valid(raw) {
		return args
	}
	if obj, ok := openaicompat.Members(raw); ok {
		if v, has := obj.Get("values"); has && !openaicompat.IsNull(v) {
			raw = v
		}
	}
	return string(normalize(raw))
}
