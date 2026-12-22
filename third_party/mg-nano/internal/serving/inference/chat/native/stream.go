package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// Next returns the next client chunk as a data-only event, then the
// [DONE] event, then io.EOF. A provider error event is a mid-stream
// *adapter.ProviderError; a stalled read past the deadline is a gateway
// timeout; a provider stream that ends before its finish reason or [DONE] is
// io.ErrUnexpectedEOF, and the handler ends the client stream without
// inventing closing events.
func (r *response) Next() (stream.Event, error) {
	if !r.isStream {
		return stream.Event{}, errors.New("Next called on a non-streaming response")
	}
	s := r.st
	for len(s.queue) == 0 {
		if s.err != nil {
			return stream.Event{}, s.err
		}
		if s.ended {
			return stream.Event{}, io.EOF
		}
		ev, err := r.reader.Next()
		if err != nil {
			s.err = r.readError(err)
			if s.err == nil {
				s.end()
			}
			continue
		}
		if string(ev.Data) == "[DONE]" {
			s.end()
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

// readError classifies a failed provider read. A clean end without [DONE]
// after a finish reason is a normal end (nil); any other end is an error.
func (r *response) readError(err error) error {
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return openaicompat.StreamReadTimeout()
		}
		return ctxErr
	}
	if errors.Is(err, io.EOF) && r.st.sawFinish {
		return nil
	}
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return fmt.Errorf("read provider stream: %w", err)
}

// streamer rewrites provider chunks for the client: the model is the
// requested group, one id is used for every chunk, finish reasons are
// mapped, and usage is held back for the final usage chunk the client asked
// for.
type streamer struct {
	modelGroup   string
	provider     string
	includeUsage bool

	id         string
	providerID string
	created    json.RawMessage
	tier       string
	usage      json.RawMessage
	sawFinish  bool

	queue []stream.Event
	ended bool
	err   error
}

func newStreamer(modelGroup, provider string, includeUsage bool) *streamer {
	return &streamer{modelGroup: modelGroup, provider: provider, includeUsage: includeUsage}
}

// handle processes one provider chunk.
func (s *streamer) handle(data []byte) error {
	obj, ok := openaicompat.Members(data)
	if !ok {
		return errors.New("provider stream chunk is not a JSON object")
	}
	if errRaw, has := obj.Get("error"); has && !openaicompat.IsNull(errRaw) {
		return openaicompat.MidStreamError(providerMessage(errRaw))
	}
	if id := obj.GetString("id"); id != "" {
		s.providerID = id
		if s.id == "" {
			s.id = id
		}
	}
	if c, has := obj.Get("created"); has && !openaicompat.IsNull(c) && s.created == nil {
		s.created = c
	}
	if t := obj.GetString("service_tier"); t != "" {
		s.tier = t
	}
	if u, has := obj.Get("usage"); has && !openaicompat.IsNull(u) {
		s.usage = u
	}
	choicesRaw, _ := obj.Get("choices")
	choices, _ := openaicompat.Array(choicesRaw)
	if len(choices) == 0 {
		// A usage-only chunk is held for the final usage chunk.
		return nil
	}
	out := openaicompat.Object{
		openaicompat.F("id", s.chunkID()),
		openaicompat.F("object", "chat.completion.chunk"),
		openaicompat.FRaw("created", s.createdValue()),
		openaicompat.F("model", s.modelGroup),
	}
	for _, f := range obj {
		switch f.Key {
		case "id", "object", "created", "model", "usage":
		case "choices":
			list := make([]json.RawMessage, 0, len(choices))
			for _, cr := range choices {
				c, _ := openaicompat.Members(cr)
				list = append(list, openaicompat.Marshal(s.translateChoice(c)))
			}
			out = append(out, openaicompat.F("choices", list))
		default:
			out = append(out, f)
		}
	}
	s.emit(out)
	return nil
}

// translateChoice maps the finish reason and exposes a delta's reasoning as
// reasoning_content.
func (s *streamer) translateChoice(c openaicompat.Object) openaicompat.Object {
	out := make(openaicompat.Object, 0, len(c))
	for _, f := range c {
		switch f.Key {
		case "finish_reason":
			if openaicompat.IsNull(f.Value) {
				out = append(out, f)
				continue
			}
			finish, _ := openaicompat.String(f.Value)
			s.sawFinish = true
			out = append(out, openaicompat.F("finish_reason", mapFinishReason(finish)))
		case "delta":
			delta, ok := openaicompat.Members(f.Value)
			if !ok {
				out = append(out, f)
				continue
			}
			if r, has := delta.Get("reasoning"); has {
				if !delta.Has("reasoning_content") {
					delta.Set("reasoning_content", json.RawMessage(r))
				}
				delta.Delete("reasoning")
			}
			out = append(out, openaicompat.F("delta", delta))
		default:
			out = append(out, f)
		}
	}
	return out
}

// providerMessage extracts the text of a provider error event.
func providerMessage(errRaw json.RawMessage) string {
	if e, ok := openaicompat.Members(errRaw); ok {
		if m, has := e.Get("message"); has {
			if text, err := openaicompat.Str(m); err == nil {
				return text
			}
		}
	}
	text, _ := openaicompat.Str(errRaw)
	return text
}

// chunkID is the id every chunk of the stream carries: the provider's first
// id, else one generated on first use.
func (s *streamer) chunkID() string {
	if s.id == "" {
		s.id = "chatcmpl-" + newUUID()
	}
	return s.id
}

func (s *streamer) createdValue() json.RawMessage {
	if s.created == nil {
		s.created = openaicompat.Marshal(time.Now().Unix())
	}
	return s.created
}

func (s *streamer) emit(chunk openaicompat.Object) {
	data, _ := chunk.MarshalJSON()
	s.queue = append(s.queue, stream.Event{Data: openaicompat.NormalizeJSON(data, maxJSONDepth), DataOnly: true})
}

// end closes the stream: the usage chunk when the client asked for
// include_usage and the provider reported usage, then [DONE].
func (s *streamer) end() {
	if s.ended {
		return
	}
	s.ended = true
	if u, ok := s.observedUsage(); ok && s.includeUsage {
		s.emit(openaicompat.Object{
			openaicompat.F("id", s.chunkID()),
			openaicompat.F("object", "chat.completion.chunk"),
			openaicompat.FRaw("created", s.createdValue()),
			openaicompat.F("model", s.modelGroup),
			openaicompat.F("choices", []json.RawMessage{}),
			openaicompat.FRaw("usage", usageJSON(openaicompat.WithoutReportedCost(s.usage, s.provider), u)),
		})
	}
	s.queue = append(s.queue, stream.Event{Data: []byte("[DONE]"), DataOnly: true})
}

// observedUsage returns the usage classes of the last usage the provider
// sent.
func (s *streamer) observedUsage() (stream.Usage, bool) {
	if s.usage == nil {
		return stream.Usage{}, false
	}
	u, ok := openaicompat.ChatUsage(s.usage)
	if !ok {
		return stream.Usage{}, false
	}
	u.ServiceTier = stream.NormalizeServiceTier(s.tier)
	openaicompat.OpenRouterCost(&u, s.provider, s.usage)
	return u, true
}

// streamUsage is the provider's usage, unknown when it sent none. It is
// final only once the stream ended.
func (s *streamer) streamUsage() stream.Usage {
	u, ok := s.observedUsage()
	if !ok {
		return stream.Usage{}
	}
	u.Final = s.ended
	return u
}
