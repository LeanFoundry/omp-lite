package native

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
	"github.com/LeanFoundry/mg-nano/internal/serving/inference/responses/respid"
	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// Done is the closing data-only event of every /v1/responses stream.
var Done = stream.Event{Data: []byte("[DONE]"), DataOnly: true}

// Stream states.
const (
	_         = iota // open: events still arrive, the zero state
	completed        // response.completed or response.incomplete was relayed
	failed           // response.failed was relayed
	finished         // Done was returned
)

// response is one accepted /v1/responses answer.
type response struct {
	ctx      context.Context
	resp     *http.Response
	isStream bool
	timeout  time.Duration
	depID    string
	group    string
	wrapID   bool
	reqID    string
	provider string

	body     []byte // client JSON (non-stream)
	usage    stream.Usage
	upstream string // provider response id

	events    *openaicompat.SSEReader
	state     int
	failedMsg string
	err       error

	closeOnce sync.Once
	closeErr  error
}

// invalidBody is the failure for a 2xx answer that is not a Responses
// object. The provider did the work, so the request must not be retried.
func invalidBody() *adapter.ProviderError {
	return openaicompat.MidStreamError("upstream returned a body that is not a Responses object")
}

// clientObject rewrites a provider response object for a client of the
// Responses API: the id becomes the gateway's response id and the model is
// the requested model group. Other callers get the provider's object as it
// is. It records the provider id and drops OpenRouter's reported cost
// (openaicompat.DropReportedCost) either way.
func (r *response) clientObject(obj *openaicompat.Object) {
	openaicompat.DropReportedCost(obj, r.provider)
	id := obj.GetString("id")
	if id != "" {
		r.upstream = id
	}
	if !r.wrapID {
		return
	}
	if id != "" {
		obj.Set("id", respid.Encode(r.depID, id))
	}
	obj.Set("model", r.group)
}

// responseUsage reads the usage, service tier, web searches and OpenRouter's
// reported cost of a provider response object.
func (r *response) responseUsage(obj openaicompat.Object) (stream.Usage, bool) {
	u, ok := openaicompat.ResponsesObjectUsage(obj)
	if ok {
		raw, _ := obj.Get("usage")
		openaicompat.OpenRouterCost(&u, r.provider, raw)
	}
	return u, ok
}

// readJSON builds the client body of a non-streaming provider answer. An
// answer that is an event stream although JSON was asked for is folded into
// its response object first (see foldEventStream).
func (r *response) readJSON(text []byte) error {
	obj, err := openaicompat.ParseObject(text)
	if err != nil && isEventStream(text, r.resp.Header) {
		if obj, err = foldEventStream(text, r.provider, r.resp.Header); err != nil {
			return err
		}
	}
	if err != nil || obj.GetString("object") != "response" {
		return invalidBody()
	}
	r.usage, _ = r.responseUsage(obj)
	r.clientObject(&obj)
	body, err := obj.MarshalJSON()
	if err != nil {
		return invalidBody()
	}
	r.body = body
	return nil
}

// Header returns the provider's response headers.
func (r *response) Header() http.Header { return r.resp.Header }

// Next returns the next client event. Provider events are relayed as data-only
// events; the response object inside response.created, response.in_progress,
// response.completed, response.incomplete and response.failed gets the client
// id and model, every other event is relayed as received. Payloads that are
// not JSON objects are skipped.
//
// After response.completed or response.incomplete it returns Done, then
// io.EOF. After response.failed it returns Done, then a *adapter.ProviderError
// with the failed response's message. A provider stream that ends without a
// terminal event is a *adapter.ProviderError.
func (r *response) Next() (stream.Event, error) {
	if !r.isStream {
		return stream.Event{}, errors.New("Next called on a JSON response")
	}
	if r.err != nil {
		return stream.Event{}, r.err
	}
	switch r.state {
	case completed:
		r.state = finished
		r.err = io.EOF
		return Done, nil
	case failed:
		r.state = finished
		r.err = openaicompat.MidStreamError(r.failedMsg)
		return stream.Event{}, r.err
	}
	for {
		ev, err := r.events.Next()
		if err != nil {
			r.err = r.readError(err)
			return stream.Event{}, r.err
		}
		data := bytes.TrimSpace(ev.Data)
		if string(data) == "[DONE]" {
			r.err = openaicompat.MidStreamError("upstream stream ended before the response finished")
			return stream.Event{}, r.err
		}
		if out, ok := r.event(data); ok {
			return out, nil
		}
	}
}

// readError maps a failed read of the provider stream.
func (r *response) readError(err error) error {
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			return openaicompat.TransportError(r.ctx, ctxErr, true, r.timeout)
		}
		return openaicompat.MidStreamError("upstream stream ended before the response finished")
	case errors.Is(err, openaicompat.ErrSSETooLarge):
		return openaicompat.MidStreamError("upstream stream event exceeds the size limit")
	}
	return openaicompat.TransportError(r.ctx, err, true, r.timeout)
}

// event turns one provider data payload into the client event; ok is false
// for a payload that is not a JSON object.
func (r *response) event(data []byte) (stream.Event, bool) {
	obj, err := openaicompat.ParseObject(data)
	if err != nil {
		return stream.Event{}, false
	}
	typ := obj.GetString("type")
	raw, hasResponse := obj.Get("response")
	if !hasResponse || !strings.HasPrefix(typ, "response.") {
		return stream.Event{Data: data, DataOnly: true}, true
	}
	resp, ok := openaicompat.Members(raw)
	if !ok {
		return stream.Event{Data: data, DataOnly: true}, true
	}
	switch typ {
	case "response.completed", "response.incomplete":
		r.state = completed
		if u, ok := r.responseUsage(resp); ok {
			r.usage = u
		}
	case "response.failed":
		r.state = failed
		if errRaw, ok := resp.Get("error"); ok {
			if e, ok := openaicompat.Members(errRaw); ok {
				r.failedMsg = e.GetString("message")
			}
		}
	}
	r.clientObject(&resp)
	obj.Set("response", resp)
	out, err := obj.MarshalJSON()
	if err != nil {
		return stream.Event{}, false
	}
	return stream.Event{Data: out, DataOnly: true}, true
}

// JSON returns the client body built when the provider answered.
func (r *response) JSON() ([]byte, error) {
	if r.isStream {
		return nil, errors.New("JSON called on a streaming response")
	}
	return r.body, nil
}

// Usage returns the usage the provider reported, in disjoint token classes.
func (r *response) Usage() stream.Usage { return r.usage }

// ProviderRequestID returns the provider response id, else the x-request-id
// header, else "".
func (r *response) ProviderRequestID() string {
	if r.upstream != "" {
		return r.upstream
	}
	return r.reqID
}

// Close closes the provider response body.
func (r *response) Close() error {
	r.closeOnce.Do(func() { r.closeErr = r.resp.Body.Close() })
	return r.closeErr
}
