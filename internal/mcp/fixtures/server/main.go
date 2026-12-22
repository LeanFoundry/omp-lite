// Test fixture MCP server for internal/mcp tests. Modes:
//
//	-mode stdio     JSON lines on stdin/stdout
//	-mode http      one JSON response per POST
//	-mode http-sse  one SSE response per POST, with progress notifications
//	-mode http401   every POST is refused with 401
//
// The tool set is echo, sum, progress, fail, and crash. tools/list paginates
// once so the client's cursor handling is exercised.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
)

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type reply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// weirdSchema adds a tool whose inputSchema is the boolean schema `true`.
var weirdSchema bool

func toolList(page2 bool) map[string]any {
	readOnly := map[string]any{"readOnlyHint": true}
	var tools []any
	if !page2 {
		tools = []any{
			map[string]any{"name": "echo", "description": "Echo text", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []string{"text"}}, "annotations": readOnly},
			map[string]any{"name": "sum", "description": "Add a and b", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "number"}, "b": map[string]any{"type": "number"}}, "required": []string{"a", "b"}}, "annotations": readOnly},
		}
		if weirdSchema {
			tools = append(tools, map[string]any{"name": "weird", "description": "Boolean schema", "inputSchema": true})
		}
		return map[string]any{"tools": tools, "nextCursor": "page2"}
	}
	tools = []any{
		map[string]any{"name": "progress", "description": "Report progress", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}, "annotations": readOnly},
		map[string]any{"name": "fail", "description": "Always fails", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
		map[string]any{"name": "crash", "description": "Exits the server", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
	}
	return map[string]any{"tools": tools}
}

// dispatch handles one decoded request. notify is called for every progress
// notification the response should carry (SSE mode).
func dispatch(req message, notify func(map[string]any)) reply {
	out := reply{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		out.Result = map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
			"serverInfo":      map[string]any{"name": "fixture", "version": "1.0.0"},
		}
	case "notifications/initialized":
		return reply{}
	case "ping":
		out.Result = map[string]any{}
	case "tools/list":
		var params struct {
			Cursor string `json:"cursor"`
		}
		_ = json.Unmarshal(req.Params, &params)
		if params.Cursor != "" && params.Cursor != "page2" {
			out.Error = &rpcError{Code: -32602, Message: "invalid cursor"}
			break
		}
		out.Result = toolList(params.Cursor == "page2")
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
			Meta      struct {
				ProgressToken any `json:"progressToken"`
			} `json:"_meta"`
		}
		_ = json.Unmarshal(req.Params, &params)
		switch params.Name {
		case "echo":
			text, _ := params.Arguments["text"].(string)
			out.Result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
		case "sum":
			a, _ := params.Arguments["a"].(float64)
			b, _ := params.Arguments["b"].(float64)
			out.Result = map[string]any{"content": []any{map[string]any{"type": "text", "text": fmt.Sprintf("%.0f", a+b)}}}
		case "progress":
			token := params.Meta.ProgressToken
			notify(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": map[string]any{"progressToken": token, "progress": 1, "total": 2, "message": "half"}})
			notify(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": map[string]any{"progressToken": token, "progress": 2, "total": 2}})
			out.Result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "done"}}}
		case "fail":
			out.Result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "deliberate failure"}}, "isError": true}
		case "crash":
			os.Exit(4)
		default:
			out.Error = &rpcError{Code: -32602, Message: "unknown tool " + params.Name}
		}
	default:
		out.Error = &rpcError{Code: -32601, Message: "method not found"}
	}
	return out
}

func runStdio() {
	writer := bufio.NewWriter(os.Stdout)
	var writeMu sync.Mutex
	send := func(value any) {
		raw, _ := json.Marshal(value)
		writeMu.Lock()
		writer.Write(append(raw, '\n'))
		writer.Flush()
		writeMu.Unlock()
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		line, err := reader.ReadString('\n')
		if strings.TrimSpace(line) != "" {
			var req message
			if json.Unmarshal([]byte(line), &req) == nil {
				reply := dispatch(req, func(notification map[string]any) { send(notification) })
				if reply.JSONRPC != "" {
					send(reply)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func runHTTP(mode string) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("listening on http://%s\n", listener.Addr().String())
	os.Stdout.Sync()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode == "http401" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"authentication required"}`))
			return
		}
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		var req message
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Mcp-Session-Id", "fixture-session")
		if req.Method == "notifications/initialized" || len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if mode == "http-sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			flush := func() {
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
			reply := dispatch(req, func(notification map[string]any) {
				raw, _ := json.Marshal(notification)
				fmt.Fprintf(w, "event: message\ndata: %s\n\n", raw)
				flush()
			})
			raw, _ := json.Marshal(reply)
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", raw)
			flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		reply := dispatch(req, func(map[string]any) {})
		_ = json.NewEncoder(w).Encode(reply)
	})
	if err := http.Serve(listener, handler); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}

func main() {
	mode := flag.String("mode", "stdio", "stdio | http | http-sse | http401")
	flag.BoolVar(&weirdSchema, "weird-schema", false, "list a tool with a non-object inputSchema")
	flag.Parse()
	switch *mode {
	case "stdio":
		runStdio()
	default:
		runHTTP(*mode)
	}
}
