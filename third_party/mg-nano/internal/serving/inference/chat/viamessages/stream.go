package viamessages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// toolBlock tracks one streamed tool_use block.
type toolBlock struct {
	index    int
	jsonTool bool
	deltas   int
	nonEmpty bool
	// input is a non-empty input a proxy sent whole in content_block_start;
	// it is used when no input_json_delta follows.
	input string
}

// defaultMaxEvent bounds one provider event when the caller sets no limit;
// it matches the SSE reader's default.
const defaultMaxEvent = 4 << 20

// Stream translates an Anthropic Messages event stream into Chat Completions
// chunks. Usage is read from message_start and message_delta by the shared
// stream state machine.
type Stream struct {
	ctx          context.Context
	sse          *openaicompat.SSEReader
	id           string
	created      int64
	model        string
	jsonMode     bool
	includeUsage bool

	queue      []stream.Event
	done       bool
	err        error
	roleSent   bool
	toolIndex  int
	toolsSent  bool
	jsonStream bool
	blocks     map[int]*toolBlock
	finish     string
	usage      *stream.Machine
}

// NewStream returns a translator reading Anthropic SSE from r.
func NewStream(ctx context.Context, r io.Reader, maxEvent int, id string, created int64, model string, jsonMode, includeUsage bool) *Stream {
	if maxEvent <= 0 {
		maxEvent = defaultMaxEvent
	}
	return &Stream{ctx: ctx, sse: openaicompat.NewSSEReader(r, maxEvent), id: id, created: created, model: model,
		jsonMode: jsonMode, includeUsage: includeUsage, toolIndex: -1, blocks: map[int]*toolBlock{}, usage: stream.NewMachine()}
}

// Next returns the next chunk event, [DONE] last, then io.EOF. A provider
// `error` event is returned as a mid-stream *adapter.ProviderError; a
// provider stream that ends before message_stop is io.ErrUnexpectedEOF.
func (s *Stream) Next() (stream.Event, error) {
	for len(s.queue) == 0 {
		if s.err != nil {
			return stream.Event{}, s.err
		}
		if s.done {
			return stream.Event{}, io.EOF
		}
		ev, err := s.sse.Next()
		if err != nil {
			s.err = s.readError(err)
			continue
		}
		if err := s.handle(ev.Data); err != nil {
			s.err = err
		}
	}
	ev := s.queue[0]
	s.queue = s.queue[1:]
	return ev, nil
}

// readError classifies a failed provider read.
func (s *Stream) readError(err error) error {
	if ctxErr := s.ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return openaicompat.StreamReadTimeout()
		}
		return ctxErr
	}
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	if errors.Is(err, openaicompat.ErrSSETooLarge) {
		return err
	}
	return fmt.Errorf("read provider stream: %w", err)
}

func (s *Stream) handle(data []byte) error {
	obj, ok := openaicompat.Members(data)
	if !ok {
		return errors.New("provider stream event is not a JSON object")
	}
	typ := obj.GetString("type")
	switch typ {
	case "message_start", "message_delta":
		// Only the usage is taken from these two events; the machine is not
		// asked to check the block events, so it cannot reject a stream the
		// translation can still serve.
		_ = s.usage.Accept(stream.Event{Name: typ, Data: data})
	}
	switch typ {
	case "content_block_start":
		idx, _ := intValue(mustGet(obj, "index"))
		cb, _ := openaicompat.Members(mustGet(obj, "content_block"))
		switch cb.GetString("type") {
		case "text":
			s.emit(nil, cb.GetString("text"), nil)
		case "thinking":
			// Proxies may send the whole block at its start.
			if text, sig := cb.GetString("thinking"), cb.GetString("signature"); text != "" || sig != "" {
				s.emitThinking(text, sig)
			}
		case "server_tool_use", "web_search_tool_result":
			// Tool runs Anthropic did itself: the client has nothing to
			// answer, so they are neither tool calls nor chunks.
		case "tool_use":
			tb := &toolBlock{jsonTool: s.jsonMode && cb.GetString("name") == jsonToolName}
			if in, ok := openaicompat.Members(mustGet(cb, "input")); ok && len(in) > 0 {
				tb.input = string(mustRaw(in))
			}
			s.blocks[idx] = tb
			if tb.jsonTool {
				// The json tool becomes message text: its start produces no chunk.
				s.jsonStream = true
				return nil
			}
			s.toolIndex++
			tb.index = s.toolIndex
			call := openaicompat.Object{openaicompat.F("id", cb.GetString("id")),
				openaicompat.F("function", openaicompat.Object{openaicompat.F("arguments", ""), openaicompat.F("name", cb.GetString("name"))}),
				openaicompat.F("type", "function"), openaicompat.F("index", tb.index)}
			s.emit(nil, "", []openaicompat.Object{call})
		case "redacted_thinking":
			block := normalize(json.RawMessage(mustRaw(cb)))
			s.emit(openaicompat.Object{openaicompat.F("thinking_blocks", []json.RawMessage{block})}, "", nil)
		}
	case "content_block_delta":
		idx, _ := intValue(mustGet(obj, "index"))
		d, _ := openaicompat.Members(mustGet(obj, "delta"))
		switch d.GetString("type") {
		case "text_delta":
			s.emit(nil, d.GetString("text"), nil)
		case "input_json_delta":
			partial := d.GetString("partial_json")
			tb := s.blocks[idx]
			if tb == nil {
				return nil
			}
			tb.deltas++
			if partial != "" {
				tb.nonEmpty = true
			}
			if tb.jsonTool {
				s.emit(nil, partial, nil)
				return nil
			}
			s.emit(nil, "", []openaicompat.Object{toolDelta(partial, tb.index)})
		case "thinking_delta":
			s.emitThinking(d.GetString("thinking"), "")
		case "signature_delta":
			s.emitThinking("", d.GetString("signature"))
		}
	case "content_block_stop":
		idx, _ := intValue(mustGet(obj, "index"))
		// A tool without argument deltas gets the input of its start block.
		if tb := s.blocks[idx]; tb != nil && tb.deltas == 0 && tb.input != "" {
			if tb.jsonTool {
				s.emit(nil, tb.input, nil)
			} else {
				s.emit(nil, "", []openaicompat.Object{toolDelta(tb.input, tb.index)})
			}
		}
		// A tool whose argument deltas were all empty gets "{}".
		if tb := s.blocks[idx]; tb != nil && tb.deltas > 0 && !tb.nonEmpty {
			if tb.jsonTool {
				s.emit(nil, "{}", nil)
			} else {
				s.emit(nil, "", []openaicompat.Object{toolDelta("{}", tb.index)})
			}
		}
	case "message_delta":
		d, _ := openaicompat.Members(mustGet(obj, "delta"))
		if r := d.GetString("stop_reason"); r != "" {
			s.finish = mapFinish(r)
		}
	case "message_stop":
		s.end()
	case "error":
		return openaicompat.MidStreamError(errorMessage(mustGet(obj, "error")))
	}
	return nil
}

func mustRaw(o openaicompat.Object) []byte {
	d, _ := o.MarshalJSON()
	return d
}

func toolDelta(partial string, index int) openaicompat.Object {
	return openaicompat.Object{openaicompat.F("function", openaicompat.Object{openaicompat.F("arguments", partial)}),
		openaicompat.F("type", "function"), openaicompat.F("index", index)}
}

func (s *Stream) emitThinking(text, signature string) {
	block := openaicompat.Object{openaicompat.F("type", "thinking"), openaicompat.F("thinking", text), openaicompat.F("signature", signature)}
	s.emit(openaicompat.Object{
		openaicompat.F("reasoning_content", text),
		openaicompat.F("thinking_blocks", []openaicompat.Object{block}),
	}, "", nil)
}

// emit queues a delta chunk: lead members, content, role on the first chunk,
// tool_calls. A chunk with nothing but empty content is dropped.
func (s *Stream) emit(lead openaicompat.Object, content string, tools []openaicompat.Object) {
	if lead == nil && content == "" && tools == nil {
		return
	}
	delta := append(openaicompat.Object{}, lead...)
	delta.Set("content", content)
	if !s.roleSent {
		delta.Set("role", "assistant")
		s.roleSent = true
	}
	if tools != nil {
		delta.Set("tool_calls", tools)
		s.toolsSent = true
	}
	s.queue = append(s.queue, s.chunk(openaicompat.Object{openaicompat.F("index", 0), openaicompat.F("delta", delta)}, nil))
}

func (s *Stream) chunk(choice openaicompat.Object, usage openaicompat.Object) stream.Event {
	c := openaicompat.Object{openaicompat.F("id", s.id), openaicompat.F("created", s.created), openaicompat.F("model", s.model),
		openaicompat.F("object", "chat.completion.chunk"), openaicompat.F("choices", []openaicompat.Object{choice})}
	if usage != nil {
		c.Set("usage", usage)
	}
	data, _ := c.MarshalJSON()
	return stream.Event{Data: data, DataOnly: true}
}

// end queues the finish chunk, the usage chunk when the client asked for
// usage, and [DONE].
func (s *Stream) end() {
	if s.done {
		return
	}
	s.done = true
	finish := s.finish
	if finish == "" {
		finish = "stop"
	}
	if s.toolsSent {
		finish = "tool_calls"
	}
	if s.jsonStream {
		finish = "stop"
	}
	s.queue = append(s.queue, s.chunk(openaicompat.Object{openaicompat.F("finish_reason", finish), openaicompat.F("index", 0),
		openaicompat.F("delta", openaicompat.Object{})}, nil))
	if s.includeUsage {
		s.queue = append(s.queue, s.chunk(openaicompat.Object{openaicompat.F("index", 0), openaicompat.F("delta", openaicompat.Object{})},
			usageObject(s.usage.Usage())))
	}
	s.queue = append(s.queue, stream.Event{Data: []byte("[DONE]"), DataOnly: true})
}

// Usage returns the usage observed so far in token classes. It is final
// once the provider's closing message_delta arrived.
func (s *Stream) Usage() stream.Usage {
	return s.usage.Usage()
}
