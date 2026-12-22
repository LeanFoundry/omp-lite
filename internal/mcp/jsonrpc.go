package mcp

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// rpcRequest is one JSON-RPC 2.0 request or notification. A notification has
// no ID.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// rpcMessage decodes both responses and server-to-client messages.
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// rpcError is a JSON-RPC error object. Its message is surfaced verbatim so a
// server's own error detail reaches the model.
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("MCP error %d: %s (%s)", e.Code, e.Message, truncate(string(e.Data), 300))
	}
	return fmt.Sprintf("MCP error %d: %s", e.Code, e.Message)
}

// requestReply answers a server-initiated request. Only the two methods the
// native host can satisfy are answered; everything else is method-not-found.
func requestReply(msg rpcMessage) map[string]any {
	reply := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(msg.ID)}
	switch msg.Method {
	case "ping":
		reply["result"] = map[string]any{}
	case "roots/list":
		reply["result"] = map[string]any{"roots": []any{}}
	default:
		reply["error"] = rpcError{Code: -32601, Message: "method not found"}
	}
	return reply
}

// requestSeq numbers this host's JSON-RPC ids.
var requestSeq atomic.Uint64

func nextRequestID() string {
	return fmt.Sprintf("omp-%d", requestSeq.Add(1))
}

// progressTokenOf extracts a progress token as a string. Numbers and strings
// are accepted, matching the protocol's string | number token type.
func progressTokenOf(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	switch token := value.(type) {
	case string:
		return token, true
	case float64:
		return strconv.FormatFloat(token, 'f', -1, 64), true
	default:
		return "", false
	}
}

// withProgressToken adds _meta.progressToken to a params object without
// mutating the caller's value.
func withProgressToken(params any, token string) (json.RawMessage, error) {
	doc := map[string]any{}
	switch value := params.(type) {
	case nil:
	case json.RawMessage:
		if len(value) > 0 {
			if err := json.Unmarshal(value, &doc); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for key, item := range value {
			doc[key] = item
		}
	default:
		raw, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, err
		}
	}
	meta, _ := doc["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["progressToken"] = token
	doc["_meta"] = meta
	return json.Marshal(doc)
}

// marshalParams encodes nil as an empty object, as JSON-RPC servers expect.
func marshalParams(params any) (json.RawMessage, error) {
	switch value := params.(type) {
	case nil:
		return json.RawMessage("{}"), nil
	case json.RawMessage:
		if len(value) == 0 {
			return json.RawMessage("{}"), nil
		}
		return value, nil
	default:
		return json.Marshal(params)
	}
}

func truncate(text string, limit int) string {
	text = strings.TrimSpace(text)
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}
