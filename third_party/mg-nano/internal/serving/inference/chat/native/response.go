package native

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// maxJSONDepth bounds the nesting the final compact re-encoding rewrites
// member by member; deeper values are copied as the provider wrote them.
const maxJSONDepth = 64

// response is one accepted Chat Completions answer.
type response struct {
	ctx        context.Context
	resp       *http.Response
	isStream   bool
	modelGroup string
	provider   string
	maxJSON    int
	reqID      string
	// searches is the number of web searches the provider ran, which its
	// usage object does not report.
	searches int

	usage      stream.Usage
	providerID string
	consumed   bool

	reader *openaicompat.SSEReader
	st     *streamer

	closeOnce sync.Once
	closeErr  error
}

func newResponse(ctx context.Context, resp *http.Response, req *adapter.Request, provider string, includeUsage bool, maxEvent, maxJSON int) *response {
	r := &response{
		ctx:        ctx,
		resp:       resp,
		isStream:   req.Stream,
		modelGroup: req.Model,
		provider:   provider,
		maxJSON:    maxJSON,
		reqID:      resp.Header.Get("x-request-id"),
	}
	if req.Stream {
		r.reader = openaicompat.NewSSEReader(resp.Body, maxEvent)
		r.st = newStreamer(req.Model, provider, includeUsage)
	}
	return r
}

// Header returns the provider's response headers; the server echoes them
// as x-mg-upstream-* and sets the content type.
func (r *response) Header() http.Header {
	return r.resp.Header.Clone()
}

// JSON returns the provider completion with the model restamped to the
// requested group and the usage in the OpenAI shape.
func (r *response) JSON() ([]byte, error) {
	if r.isStream {
		return nil, errors.New("JSON called on a streaming response")
	}
	if r.consumed {
		return nil, errors.New("JSON called twice")
	}
	r.consumed = true
	data, over, err := openaicompat.ReadLimited(r.resp.Body, r.maxJSON)
	if err != nil {
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("read provider response: %w", err)
	}
	if over {
		return nil, fmt.Errorf("provider response exceeds %d bytes", r.maxJSON)
	}
	obj, ok := openaicompat.Members(data)
	if !ok {
		return nil, errors.New("provider response is not a JSON object")
	}
	usageRaw, _ := obj.Get("usage")
	if u, ok := openaicompat.ChatUsage(usageRaw); ok {
		tier, _ := obj.Get("service_tier")
		tierName, _ := openaicompat.String(tier)
		u.ServiceTier = stream.NormalizeServiceTier(tierName)
		openaicompat.OpenRouterCost(&u, r.provider, usageRaw)
		r.usage = u
	}
	openaicompat.DropReportedCost(&obj, r.provider)
	out, id := translateJSON(obj, r.modelGroup, r.usage)
	r.providerID = id
	return out, nil
}

// Usage returns the provider's usage and its web searches as units.
func (r *response) Usage() stream.Usage {
	if r.isStream {
		return openaicompat.WithSearches(r.st.streamUsage(), r.searches)
	}
	return openaicompat.WithSearches(r.usage, r.searches)
}

// ProviderRequestID returns the provider completion id, else the
// x-request-id header, else "".
func (r *response) ProviderRequestID() string {
	id := r.providerID
	if r.isStream {
		id = r.st.providerID
	}
	if id != "" {
		return id
	}
	return r.reqID
}

// Close closes the provider response body.
func (r *response) Close() error {
	r.closeOnce.Do(func() { r.closeErr = r.resp.Body.Close() })
	return r.closeErr
}

// translateJSON returns the provider completion as the client receives it:
// id, object, created and model first (a missing id or created is filled
// in, model is the requested group), then the provider's other members in
// their order. Choices get a mapped finish_reason and a normalized message,
// and usage is rebuilt from the observed token classes. It also returns the
// provider's completion id.
func translateJSON(resp openaicompat.Object, modelGroup string, u stream.Usage) ([]byte, string) {
	id := resp.GetString("id")
	providerID := id
	if id == "" {
		id = "chatcmpl-" + newUUID()
	}
	created, ok := resp.Get("created")
	if !ok || openaicompat.IsNull(created) {
		created = openaicompat.Marshal(time.Now().Unix())
	}
	object := resp.GetString("object")
	if object == "" {
		object = "chat.completion"
	}
	out := openaicompat.Object{
		openaicompat.F("id", id),
		openaicompat.F("object", object),
		openaicompat.FRaw("created", created),
		openaicompat.F("model", modelGroup),
	}
	for _, f := range resp {
		switch f.Key {
		case "id", "object", "created", "model":
		case "choices":
			choices, _ := openaicompat.Array(f.Value)
			list := make([]json.RawMessage, 0, len(choices))
			for i, cr := range choices {
				c, _ := openaicompat.Members(cr)
				list = append(list, openaicompat.Marshal(translateChoice(c, i)))
			}
			out = append(out, openaicompat.F("choices", list))
		case "usage":
			if u.Known {
				out = append(out, openaicompat.FRaw("usage", usageJSON(f.Value, u)))
			}
		default:
			out = append(out, f)
		}
	}
	if !out.Has("choices") {
		out = append(out, openaicompat.F("choices", []json.RawMessage{}))
	}
	data, _ := out.MarshalJSON()
	return openaicompat.NormalizeJSON(data, maxJSONDepth), providerID
}

// translateChoice returns one choice: the finish reason mapped to the
// protocol's values ("stop" when missing, "tool_calls" when a stop carries
// tool calls), the index, the normalized message, and the provider's other
// choice members.
func translateChoice(c openaicompat.Object, index int) openaicompat.Object {
	msgRaw, _ := c.Get("message")
	msg, _ := openaicompat.Members(msgRaw)
	finish := mapFinishReason(c.GetString("finish_reason"))
	if tc, ok := msg.Get("tool_calls"); ok {
		if calls, isList := openaicompat.Array(tc); isList && len(calls) > 0 && finish == "stop" {
			finish = "tool_calls"
		}
	}
	out := openaicompat.Object{
		openaicompat.F("index", index),
		openaicompat.F("message", translateMessage(msg)),
		openaicompat.F("finish_reason", finish),
	}
	for _, f := range c {
		switch f.Key {
		case "index", "message", "finish_reason":
		default:
			out = append(out, f)
		}
	}
	return out
}

// translateMessage returns the message with a role, the reasoning exposed as
// reasoning_content (from reasoning_content, reasoning, or a leading think
// tag of the content), tool calls with a type, and every other provider
// member unchanged. An empty tool call list is removed.
func translateMessage(msg openaicompat.Object) openaicompat.Object {
	reasoning, content := openaicompat.ReasoningOf(msg)
	out := openaicompat.Object{}
	role, _ := msg.Get("role")
	if !openaicompat.Truthy(role) {
		role = openaicompat.Marshal("assistant")
	}
	out = append(out, openaicompat.FRaw("role", role))
	if content == nil {
		content = json.RawMessage("null")
	}
	out = append(out, openaicompat.FRaw("content", content))
	if openaicompat.Truthy(reasoning) {
		out = append(out, openaicompat.FRaw("reasoning_content", reasoning))
	}
	for _, f := range msg {
		switch f.Key {
		case "role", "content", "reasoning", "reasoning_content":
		case "tool_calls":
			calls, isList := openaicompat.Array(f.Value)
			if !isList || len(calls) == 0 {
				continue
			}
			list := make([]json.RawMessage, 0, len(calls))
			for _, cr := range calls {
				call, ok := openaicompat.Members(cr)
				if !ok {
					list = append(list, cr)
					continue
				}
				if openaicompat.IsNull(rawOf(call, "type")) {
					call.Set("type", "function")
				}
				list = append(list, openaicompat.Marshal(call))
			}
			out = append(out, openaicompat.F("tool_calls", list))
		default:
			out = append(out, f)
		}
	}
	return out
}

func rawOf(o openaicompat.Object, key string) json.RawMessage {
	v, _ := o.Get(key)
	return v
}

// usageJSON returns the OpenAI usage object for the observed classes:
// prompt_tokens counts uncached input, cache reads and writes,
// completion_tokens counts output and reasoning, cached_tokens is the cache
// read count and reasoning_tokens the reasoning count. Other members of the
// provider's usage and of its detail objects are kept.
func usageJSON(raw json.RawMessage, u stream.Usage) json.RawMessage {
	provider, _ := openaicompat.Members(raw)
	out := openaicompat.Object{
		openaicompat.F("prompt_tokens", u.Prompt()),
		openaicompat.F("completion_tokens", u.Completion()),
		openaicompat.F("total_tokens", u.Total()),
	}
	prompt, _ := openaicompat.Members(rawOf(provider, "prompt_tokens_details"))
	prompt.Set("cached_tokens", u.CacheRead)
	out = append(out, openaicompat.F("prompt_tokens_details", prompt))
	completion, _ := openaicompat.Members(rawOf(provider, "completion_tokens_details"))
	completion.Set("reasoning_tokens", u.Reasoning)
	out = append(out, openaicompat.F("completion_tokens_details", completion))
	for _, f := range provider {
		switch f.Key {
		case "prompt_tokens", "completion_tokens", "total_tokens", "prompt_tokens_details", "completion_tokens_details":
		default:
			if !openaicompat.IsNull(f.Value) {
				out = append(out, f)
			}
		}
	}
	data, _ := out.MarshalJSON()
	return data
}

// finishReasons maps the finish reasons compatible providers report onto the
// four values of the protocol (stop, length, tool_calls, content_filter) and
// the legacy function_call.
var finishReasons = map[string]string{
	"stop": "stop", "length": "length", "tool_calls": "tool_calls", "function_call": "function_call",
	"content_filter": "content_filter",
	"stop_sequence":  "stop", "end_turn": "stop", "COMPLETE": "stop", "ERROR": "stop", "eos_token": "stop",
	"eos": "stop", "STOP": "stop", "FINISH_REASON_UNSPECIFIED": "stop", "MALFORMED_FUNCTION_CALL": "stop",
	"TOO_MANY_TOOL_CALLS": "stop", "MALFORMED_RESPONSE": "stop",
	"max_tokens": "length", "compaction": "length", "MAX_TOKENS": "length",
	"tool_use": "tool_calls",
	"refusal":  "content_filter", "ERROR_TOXIC": "content_filter", "SAFETY": "content_filter",
	"RECITATION": "content_filter", "LANGUAGE": "content_filter", "OTHER": "content_filter",
	"BLOCKLIST": "content_filter", "PROHIBITED_CONTENT": "content_filter", "SPII": "content_filter",
	"IMAGE_SAFETY": "content_filter", "IMAGE_PROHIBITED_CONTENT": "content_filter",
	"guardrail_intervened": "content_filter", "content_filtered": "content_filter",
}

// mapFinishReason maps a provider finish reason; a missing or unknown one
// is "stop".
func mapFinishReason(s string) string {
	if m, ok := finishReasons[s]; ok {
		return m
	}
	return "stop"
}

// newUUID returns a random UUID version 4.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
