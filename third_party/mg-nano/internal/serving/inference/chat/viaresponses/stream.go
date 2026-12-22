package viaresponses

import (
	"errors"
	"io"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// responseStream converts events only; transport and ownership stay with the
// wrapped Response, whose Usage and ProviderRequestID it passes through.
type responseStream struct {
	adapter.Response
	model, id                               string
	created                                 int64
	includeUsage, roleSent, toolsSent, done bool
	queue                                   []stream.Event
	usage                                   openaicompat.Object
	terminalErr                             error
}

// NewStream turns a Responses event stream into Chat Completions chunks for
// model: the assistant role on the first chunk, text, reasoning and tool call
// deltas, a finish chunk, the usage chunk when includeUsage is set, and
// [DONE]. A provider stream that fails is passed on as the same error, with
// no closing chunks.
func NewStream(resp adapter.Response, model string, includeUsage bool) adapter.Response {
	return &responseStream{Response: resp, model: model, id: newChatID(), created: time.Now().Unix(), includeUsage: includeUsage}
}

func (s *responseStream) Next() (stream.Event, error) {
	for len(s.queue) == 0 {
		if s.terminalErr != nil {
			return stream.Event{}, s.terminalErr
		}
		if s.done {
			return stream.Event{}, io.EOF
		}
		ev, err := s.Response.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.end("")
				continue
			}
			s.terminalErr = err
			return stream.Event{}, err
		}
		if string(ev.Data) == "[DONE]" {
			// The Responses stream's own terminator; the chat stream ends
			// with its own after the finish chunk.
			continue
		}
		if err := s.handle(ev.Data); err != nil {
			s.terminalErr = err
			return stream.Event{}, err
		}
	}
	ev := s.queue[0]
	s.queue = s.queue[1:]
	return ev, nil
}

func (s *responseStream) handle(data []byte) error {
	e, err := openaicompat.ParseObject(data)
	if err != nil {
		return openaicompat.MidStreamError("upstream stream event is not a JSON object")
	}
	item, _ := openaicompat.Members(responseRaw(e, "item"))
	switch e.GetString("type") {
	case "response.output_text.delta":
		d := responseRaw(e, "delta")
		if openaicompat.IsNull(d) {
			return openaicompat.MidStreamError("upstream text delta has no delta")
		}
		if text, _ := openaicompat.String(d); text != "" {
			s.emit(openaicompat.Object{openaicompat.FRaw("content", d)}, false)
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if d := responseRaw(e, "delta"); openaicompat.Truthy(d) {
			s.emit(openaicompat.Object{openaicompat.F("content", nil), openaicompat.FRaw("reasoning_content", d)}, false)
		}
	case "response.output_item.added":
		if item.GetString("type") == "function_call" {
			fn := openaicompat.Object{openaicompat.FRaw("name", responseRaw(item, "name")), openaicompat.F("arguments", e.GetString("arguments"))}
			tool := openaicompat.Object{openaicompat.FRaw("id", responseRaw(item, "call_id")), openaicompat.F("type", "function"), openaicompat.FRaw("index", streamIndex(e, "output_index")), openaicompat.F("function", fn)}
			if p := responseRaw(item, "provider_specific_fields"); openaicompat.Truthy(p) {
				if _, ok := openaicompat.Members(p); ok {
					fn.SetRaw("provider_specific_fields", p)
					tool.Set("function", fn)
					tool.SetRaw("provider_specific_fields", p)
				}
			}
			s.emit(openaicompat.Object{openaicompat.F("content", nil), openaicompat.F("tool_calls", []openaicompat.Object{tool})}, true)
		}
	case "response.function_call_arguments.delta":
		d := responseRaw(e, "delta")
		if !openaicompat.Truthy(d) {
			return openaicompat.MidStreamError("upstream function argument delta is empty")
		}
		fn := openaicompat.Object{openaicompat.FRaw("arguments", d)}
		tool := openaicompat.Object{openaicompat.F("type", "function"), openaicompat.FRaw("index", streamIndex(e, "output_index")), openaicompat.F("function", fn)}
		s.emit(openaicompat.Object{openaicompat.F("content", nil), openaicompat.F("tool_calls", []openaicompat.Object{tool})}, true)
	case "response.incomplete":
		r, _ := openaicompat.Members(responseRaw(e, "response"))
		s.captureUsage(responseRaw(r, "usage"))
		s.end("")
	case "response.completed":
		r, _ := openaicompat.Members(responseRaw(e, "response"))
		s.captureUsage(responseRaw(r, "usage"))
		items, _ := openaicompat.Array(responseRaw(r, "output"))
		reasoning := []openaicompat.Object{}
		finish := "stop"
		for _, raw := range items {
			o, _ := openaicompat.Members(raw)
			if o.GetString("type") == "function_call" {
				finish = "tool_calls"
			}
			if o.GetString("type") == "reasoning" {
				reasoning = append(reasoning, responseReasoning(o))
			}
		}
		if len(reasoning) != 0 {
			s.emit(openaicompat.Object{openaicompat.F("content", ""), openaicompat.F("reasoning_items", reasoning)}, false)
		}
		s.end(finish)
	}
	// A response.failed event ends the provider stream with an error, which
	// Next passes on; other events carry nothing for a chat client.
	return nil
}

func (s *responseStream) captureUsage(raw []byte) {
	if u, ok := openaicompat.ResponsesUsage(raw); ok {
		s.usage = usageObject(u)
	}
}

func streamIndex(o openaicompat.Object, key string) []byte {
	r := responseRaw(o, key)
	if openaicompat.IsNull(r) {
		return []byte("0")
	}
	return r
}

func (s *responseStream) emit(delta openaicompat.Object, tools bool) {
	if !s.roleSent {
		delta.Set("role", "assistant")
		s.roleSent = true
	}
	if tools {
		s.toolsSent = true
	}
	choice := openaicompat.Object{openaicompat.F("index", 0), openaicompat.F("delta", delta)}
	s.queue = append(s.queue, s.chunk(choice, nil))
}

func (s *responseStream) chunk(choice, usage openaicompat.Object) stream.Event {
	o := openaicompat.Object{openaicompat.F("id", s.id), openaicompat.F("created", s.created), openaicompat.F("model", s.model), openaicompat.F("object", "chat.completion.chunk"), openaicompat.F("choices", []openaicompat.Object{choice})}
	if usage != nil {
		o.Set("usage", usage)
	}
	return stream.Event{Data: openaicompat.Marshal(o), DataOnly: true}
}

// end queues the closing chunks once: the finish chunk, the usage chunk when
// the client asked for it and [DONE]. An empty finish is "stop", or
// "tool_calls" after a tool call.
func (s *responseStream) end(finish string) {
	if s.done {
		return
	}
	s.done = true
	if finish == "" {
		finish = "stop"
		if s.toolsSent {
			finish = "tool_calls"
		}
	}
	s.queue = append(s.queue, s.chunk(openaicompat.Object{openaicompat.F("finish_reason", finish), openaicompat.F("index", 0), openaicompat.F("delta", openaicompat.Object{})}, nil))
	if s.includeUsage && s.usage != nil {
		s.queue = append(s.queue, s.chunk(openaicompat.Object{openaicompat.F("index", 0), openaicompat.F("delta", openaicompat.Object{})}, s.usage))
	}
	s.queue = append(s.queue, stream.Event{Data: []byte("[DONE]"), DataOnly: true})
}
