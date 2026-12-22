package native

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter"
	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
)

// isEventStream reports whether a non-streaming provider answer is an event
// stream after all.
func isEventStream(text []byte, h http.Header) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(h.Get("Content-Type"))), "text/event-stream") {
		return true
	}
	text = bytes.TrimSpace(text)
	return bytes.HasPrefix(text, []byte("data:")) || bytes.HasPrefix(text, []byte("event:"))
}

// foldEventStream turns a /responses answer that arrived as an event stream,
// although the request asked for JSON, into the response object.
//
// The ChatGPT Codex backend only streams. A proxy in front of it
// folds the stream into one JSON object only when it sees response.completed
// and relays every other stream as raw events under a 200. The terminal
// response object (response.completed or response.incomplete) is the answer;
// when its output is empty, as store:false leaves it, the output is filled
// from the response.output_item.done items in arrival order. An error event
// is the provider's rejection of the request and fails with the status the
// provider gives it without streaming (see eventError). response.failed, and
// a stream without a terminal event, fail like the streaming path does.
func foldEventStream(text []byte, provider string, h http.Header) (openaicompat.Object, error) {
	events := openaicompat.NewSSEReader(bytes.NewReader(text), len(text))
	var items []byte // JSON array members, comma separated
	for {
		ev, err := events.Next()
		if errors.Is(err, io.EOF) {
			return nil, openaicompat.MidStreamError("upstream stream ended before the response finished")
		}
		if err != nil {
			return nil, invalidBody()
		}
		obj, err := openaicompat.ParseObject(bytes.TrimSpace(ev.Data))
		if err != nil {
			continue
		}
		switch obj.GetString("type") {
		case "response.output_item.done":
			if item, ok := obj.Get("item"); ok && openaicompat.Kind(item) == "object" {
				if len(items) > 0 {
					items = append(items, ',')
				}
				items = append(items, item...)
			}
		case "response.completed", "response.incomplete":
			raw, _ := obj.Get("response")
			resp, ok := openaicompat.Members(raw)
			if !ok {
				return nil, invalidBody()
			}
			if n, _ := openaicompat.ArrayLen(mustGet(resp, "output")); n == 0 && len(items) > 0 {
				resp.SetRaw("output", append(append([]byte{'['}, items...), ']'))
			}
			if !resp.Has("object") {
				resp.Set("object", "response")
			}
			return resp, nil
		case "response.failed":
			raw, _ := obj.Get("response")
			resp, _ := openaicompat.Members(raw)
			errObj, _ := openaicompat.Members(mustGet(resp, "error"))
			return nil, openaicompat.MidStreamError(errObj.GetString("message"))
		case "error":
			return nil, eventError(obj, provider, h)
		}
	}
}

// mustGet returns the raw value under key, nil when it is missing.
func mustGet(o openaicompat.Object, key string) []byte {
	raw, _ := o.Get(key)
	return raw
}

// eventError maps an error event of a Responses stream. The OpenAI wire puts
// type, code and message on the event itself; the ChatGPT backend nests them
// under "error". An error the provider answers with a client status when not
// streaming (invalid_request_error is its 400: the request itself is wrong,
// for example a function_call without its function_call_output) keeps that
// status, so it is neither retried nor held against the deployment. Any other
// error event is a mid-stream failure.
func eventError(ev openaicompat.Object, provider string, h http.Header) *adapter.ProviderError {
	e := ev
	if nested, ok := openaicompat.Members(mustGet(ev, "error")); ok {
		e = nested
	}
	status := 0
	switch typ, code := e.GetString("type"), e.GetString("code"); {
	case typ == "invalid_request_error":
		status = http.StatusBadRequest
	case typ == "authentication_error" || code == "invalid_api_key":
		status = http.StatusUnauthorized
	case typ == "permission_error":
		status = http.StatusForbidden
	case typ == "not_found_error" || code == "model_not_found":
		status = http.StatusNotFound
	case typ == "rate_limit_error" || typ == "usage_limit_reached" || code == "rate_limit_exceeded" || code == "insufficient_quota":
		status = http.StatusTooManyRequests
	}
	if status == 0 {
		return openaicompat.MidStreamError(e.GetString("message"))
	}
	body, _ := e.MarshalJSON()
	body = append(append([]byte(`{"error":`), body...), '}')
	return openaicompat.StatusError(provider, status, body, h)
}
