package server

import (
	"strings"
)

// RequestParser is an optional method of an API whose request is not a JSON
// object with a model member. ParseRequest replaces the default
// (Call.ParseJSON). It must set c.Obj (the fields the controls, the call log
// and authorization read) and c.Model (the public model name, never empty),
// and must not write anything anywhere. Call.ParseJSON covers the usual
// form.
type RequestParser interface {
	ParseRequest(c *Call) *Rejection
}

// StreamSelector is an optional method of an API whose request for a stream
// is not the body's stream member (speech: stream_format "sse"). Streams
// replaces the default. It runs after the body is parsed.
type StreamSelector interface {
	Streams(c *Call) bool
}

// parseRequest reads the body of the request with the API's parser.
func (c *Call) parseRequest() *Rejection {
	var rj *Rejection
	if p, ok := c.API.(RequestParser); ok {
		rj = p.ParseRequest(c)
	} else {
		rj = c.ParseJSON()
	}
	if rj != nil {
		return rj
	}
	if model, ok := c.Obj["model"].(string); ok {
		c.RequestedModel = model
	}
	if strings.TrimSpace(c.Model) == "" {
		return InvalidParam("model", "model must be a non-empty string")
	}
	c.Stream = c.Obj["stream"] == true
	if s, ok := c.API.(StreamSelector); ok {
		c.Stream = s.Streams(c)
	}
	return nil
}

// ParseJSON reads a JSON object body that names its model. It is the parser
// of an API without ParseRequest.
func (c *Call) ParseJSON() *Rejection {
	rj := c.parseJSONObject()
	if rj != nil {
		return rj
	}
	model, rj := bodyModel(c.Obj, true)
	if rj != nil {
		return rj
	}
	c.Model = model
	return nil
}

// parseJSONObject sets c.Obj from a JSON body and refuses form bodies.
func (c *Call) parseJSONObject() *Rejection {
	if strings.Contains(c.R.Header.Get("Content-Type"), "form") {
		return InvalidInput("the request body must be JSON")
	}
	obj, rj := ParseBody(c.Body)
	if rj != nil {
		return rj
	}
	c.Obj = obj
	return nil
}

// bodyModel reads the model member of a body object. A missing model is
// an error only when required.
func bodyModel(obj map[string]any, required bool) (string, *Rejection) {
	switch m := obj["model"].(type) {
	case nil:
		if !required {
			return "", nil
		}
		return "", InvalidParam("model", "model must be a non-empty string")
	case string:
		if strings.TrimSpace(m) == "" {
			return "", InvalidParam("model", "model must be a non-empty string")
		}
		return m, nil
	}
	return "", InvalidParam("model", "model must be a string")
}
