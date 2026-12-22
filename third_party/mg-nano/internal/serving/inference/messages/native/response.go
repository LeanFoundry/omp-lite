package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/sse"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// ErrEarlyEnd reports a provider stream that ended at an event boundary
// before message_stop.
var ErrEarlyEnd = errors.New("provider stream ended before message_stop")

// ErrCutEvent reports a provider stream that ended inside an event.
var ErrCutEvent = errors.New("provider stream ended inside an event")

// response is an accepted provider response.
type response struct {
	ctx      context.Context
	resp     *http.Response
	stream   bool
	maxJSON  int
	reqID    string
	reader   *sse.Reader
	machine  *stream.Machine
	usage    stream.Usage // non-streaming usage
	msgID    string       // non-streaming message id
	consumed bool         // JSON was called

	closeOnce sync.Once
	closeErr  error
}

func newResponse(ctx context.Context, resp *http.Response, isStream bool, maxEvent, maxJSON int) *response {
	r := &response{
		ctx:     ctx,
		resp:    resp,
		stream:  isStream,
		maxJSON: maxJSON,
		reqID:   resp.Header.Get("request-id"),
	}
	if isStream {
		r.reader = sse.NewReader(resp.Body, maxEvent)
		r.machine = stream.NewMachine()
	}
	return r
}

// Header returns the provider's response headers; the handler echoes them
// to the client under the x-mg-upstream- prefix and sets the content type.
func (r *response) Header() http.Header { return r.resp.Header }

// Next returns the next provider event after the stream machine accepted
// it. Every event is checked and the stream ends on the first violation:
// a provider error event, a protocol violation or an early end is returned
// as an *adapter.ProviderError (502 upstream_error) that wraps the cause.
// After message_stop, Next returns io.EOF.
func (r *response) Next() (stream.Event, error) {
	if !r.stream {
		return stream.Event{}, errors.New("Next called on a non-streaming response")
	}
	switch r.machine.State() {
	case stream.Completed:
		return stream.Event{}, io.EOF
	case stream.Failed, stream.Canceled:
		return stream.Event{}, r.machine.Err()
	}
	raw, err := r.reader.Next()
	if err != nil {
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			r.machine.Cancel(ctxErr)
			return stream.Event{}, ctxErr
		}
		switch {
		case errors.Is(err, io.EOF):
			err = ErrEarlyEnd
		case errors.Is(err, io.ErrUnexpectedEOF):
			err = ErrCutEvent
		default:
			err = fmt.Errorf("read provider stream: %w", err)
		}
		r.machine.Fail(err)
		return stream.Event{}, midStream("upstream stream failed", err)
	}
	ev := stream.Event{Name: raw.Name, Data: raw.Data}
	if ev.Name == "" {
		// Without an event field, the data's type names the event.
		var t struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(raw.Data, &t)
		ev.Name = t.Type
	}
	if err := r.machine.Accept(ev); err != nil {
		if errors.Is(err, stream.ErrErrorEvent) {
			return stream.Event{}, midStream(providerEventMessage(ev.Data), err)
		}
		return stream.Event{}, midStream("upstream stream violated the Messages protocol", err)
	}
	return ev, nil
}

// JSON returns the provider's Messages response body unchanged after
// checking that it is a JSON object within the size limit.
func (r *response) JSON() ([]byte, error) {
	if r.stream {
		return nil, errors.New("JSON called on a streaming response")
	}
	if r.consumed {
		return nil, errors.New("JSON called twice")
	}
	r.consumed = true
	data, err := io.ReadAll(io.LimitReader(r.resp.Body, int64(r.maxJSON)+1))
	if err != nil {
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("read provider response: %w", err)
	}
	if len(data) > r.maxJSON {
		return nil, fmt.Errorf("provider response exceeds %d bytes", r.maxJSON)
	}
	if !isJSONObject(data) {
		return nil, errors.New("provider response is not a JSON object")
	}
	var msg struct {
		ID    string          `json:"id"`
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return nil, fmt.Errorf("provider response: %w", err)
	}
	r.msgID = msg.ID
	if u, ok := stream.AnthropicUsage(msg.Usage); ok {
		r.usage = u
	}
	return data, nil
}

// Usage returns the usage observed so far.
func (r *response) Usage() stream.Usage {
	if r.stream {
		return r.machine.Usage()
	}
	return r.usage
}

// ProviderRequestID returns the message id the provider assigned, else its
// request-id header, else "".
func (r *response) ProviderRequestID() string {
	id := r.msgID
	if r.stream {
		id = r.machine.MessageID()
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

func isJSONObject(data []byte) bool {
	for _, c := range data {
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return true
		default:
			return false
		}
	}
	return false
}

// midStream wraps cause in the 502 error of a provider stream that failed
// after the response started.
func midStream(message string, cause error) *adapter.ProviderError {
	pe := openaicompat.MidStreamError(message)
	pe.Err = cause
	return pe
}

// providerEventMessage returns the message of a provider error event.
func providerEventMessage(data []byte) string {
	var ev struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &ev) != nil || ev.Error.Message == "" {
		return "upstream sent an error event"
	}
	return ev.Error.Message
}
