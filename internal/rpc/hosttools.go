package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"omp-lite/internal/agent"
	"omp-lite/internal/tools"
)

// hostTools is the bridge to the client's tools (host-tools.ts RpcHostToolBridge):
// a call goes out as host_tool_call and waits for the matching host_tool_result.
type hostTools struct {
	write     func(map[string]any)
	scrub     func(string) string // plain text
	scrubJSON func(string) string // a JSON document

	mu      sync.Mutex
	pending map[string]*pendingCall
	seq     int
	closed  string
}

type pendingCall struct {
	update func(string)
	done   chan hostResult
}

type hostResult struct {
	text    string
	isError bool
}

func newHostTools(write func(map[string]any), scrub, scrubJSON func(string) string) *hostTools {
	return &hostTools{write: write, scrub: scrub, scrubJSON: scrubJSON, pending: map[string]*pendingCall{}}
}

// toolResult reads an AgentToolResult ({content:[...]}); ok is false when the
// value is not one (host-tools.ts isAgentToolResult). isError is the result's
// own flag, which omp's agent loop turns into an error result (agent-loop.ts:3878).
func toolResult(raw json.RawMessage) (text string, isError, ok bool) {
	var result struct {
		Content []json.RawMessage `json:"content"`
		IsError json.RawMessage   `json:"isError"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Content == nil {
		return "", false, false
	}
	var parts []string
	for _, entry := range result.Content {
		var item struct {
			Type any `json:"type"`
			Text any `json:"text"`
		}
		json.Unmarshal(entry, &item) // omp only needs content to be an array; an odd item gets a placeholder
		kind, _ := item.Type.(string)
		if body, isString := item.Text.(string); kind == "text" && isString {
			parts = append(parts, body)
			continue
		}
		if kind == "" {
			kind = "part"
		}
		parts = append(parts, "["+kind+" omitted]") // a tool result carries text only
	}
	return strings.Join(parts, "\n"), truthy(result.IsError), true
}

// truthy reports whether a JSON value is truthy in JavaScript, which is how omp
// tests the frame's isError (host-tools.ts handleResult).
func truthy(raw json.RawMessage) bool {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	}
	return true
}

// handle takes a host_tool_result or host_tool_update frame. It reports false
// for a malformed frame, which then falls through as an unknown command.
func (h *hostTools) handle(kind, id string, hasID bool, raw map[string]json.RawMessage) bool {
	if !hasID {
		return false
	}
	if kind == "host_tool_update" {
		text, _, ok := toolResult(raw["partialResult"])
		if !ok {
			return false
		}
		h.mu.Lock()
		call := h.pending[id]
		h.mu.Unlock()
		if call != nil && call.update != nil {
			call.update(h.scrub(text))
		}
		return true
	}
	text, resultFlag, ok := toolResult(raw["result"])
	if !ok {
		return false
	}
	isError := truthy(raw["isError"])
	h.mu.Lock()
	call := h.pending[id]
	delete(h.pending, id)
	h.mu.Unlock()
	if call != nil {
		if isError { // the frame's flag rejects the call with the text as the message
			if text = strings.TrimSpace(text); text == "" {
				text = "Host tool execution failed"
			}
		}
		call.done <- hostResult{text: text, isError: isError || resultFlag}
	}
	return true
}

// close fails every pending and future call (host-tools.ts close).
func (h *hostTools) close(message string) {
	h.mu.Lock()
	h.closed = message
	pending := h.pending
	h.pending = map[string]*pendingCall{}
	h.mu.Unlock()
	for _, call := range pending {
		call.done <- hostResult{text: message, isError: true}
	}
}

// hostTool is one client tool, registered as a tools.Handler.
type hostTool struct {
	bridge *hostTools
	tool   agent.Tool
}

func (t *hostTool) Tool() agent.Tool { return t.tool }

func (t *hostTool) Execute(ctx context.Context, args json.RawMessage, tc *tools.Context) (agent.ToolResult, error) {
	h := t.bridge
	failed := func(text string) (agent.ToolResult, error) {
		return agent.ToolResult{Content: text, IsError: true}, nil
	}
	aborted := fmt.Sprintf("Host tool %q was aborted", t.tool.Name)
	if ctx.Err() != nil {
		return failed(aborted)
	}
	// the wire type of a host_tool_call declares arguments as an object
	var object map[string]json.RawMessage
	if json.Unmarshal(args, &object) != nil || object == nil {
		return failed(fmt.Sprintf("Host tool %q needs its arguments as a JSON object", t.tool.Name))
	}
	call := &pendingCall{done: make(chan hostResult, 1)}
	if tc != nil {
		call.update = tc.Snapshot // host-tools.ts:112 forwards the whole partial result
	}
	h.mu.Lock()
	if h.closed != "" {
		message := h.closed
		h.mu.Unlock()
		return failed(message)
	}
	h.seq++
	id := fmt.Sprintf("host-%d", h.seq)
	h.pending[id] = call
	h.mu.Unlock()

	toolCallID := ""
	if tc != nil {
		toolCallID = tc.ToolCallID
	}
	// The loop restored secrets in args; the client gets the placeholders. The
	// arguments are JSON text, so a secret with a newline or quote is escaped
	// there and only a JSON-aware scrub finds it.
	h.write(map[string]any{
		"type": "host_tool_call", "id": id, "toolCallId": toolCallID, "toolName": t.tool.Name,
		"arguments": json.RawMessage(h.scrubJSON(string(args))),
	})
	select {
	case res := <-call.done:
		return agent.ToolResult{Content: res.text, IsError: res.isError}, nil
	case <-ctx.Done():
		h.mu.Lock()
		delete(h.pending, id)
		h.seq++
		cancelID := fmt.Sprintf("host-%d", h.seq)
		h.mu.Unlock()
		h.write(map[string]any{"type": "host_tool_cancel", "id": cancelID, "targetId": id})
		return failed(aborted)
	}
}

// hostToolDefinition is one entry of set_host_tools.
type hostToolDefinition struct {
	Name        string          `json:"name"`
	Label       string          `json:"label"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Hidden      bool            `json:"hidden"`
}

// define validates the definitions as normalizeHostToolDefinitions does and
// returns the handlers and the names of the hidden tools.
func (h *hostTools) define(raw json.RawMessage) (handlers []tools.Handler, names, hidden []string, err error) {
	var defs []hostToolDefinition
	if err := json.Unmarshal(raw, &defs); err != nil {
		return nil, nil, nil, fmt.Errorf("tools must be an array of host tool definitions")
	}
	for i, def := range defs {
		name := strings.TrimSpace(def.Name)
		if name == "" {
			return nil, nil, nil, fmt.Errorf("Host tool at index %d must provide a non-empty name", i)
		}
		if strings.HasPrefix(name, "mcp__") {
			return nil, nil, nil, fmt.Errorf("RPC host tool %q uses the \"mcp__\" prefix, which is reserved for MCP tools", name)
		}
		description := strings.TrimSpace(def.Description)
		if description == "" {
			return nil, nil, nil, fmt.Errorf("Host tool %q must provide a non-empty description", name)
		}
		var schema map[string]json.RawMessage
		if json.Unmarshal(def.Parameters, &schema) != nil || schema == nil {
			return nil, nil, nil, fmt.Errorf("Host tool %q must provide a JSON Schema object", name)
		}
		label := strings.TrimSpace(def.Label)
		if label == "" {
			label = name
		}
		handlers = append(handlers, &hostTool{bridge: h, tool: agent.Tool{
			Name: name, Label: label, Description: description, Schema: string(def.Parameters), Approval: "read",
		}})
		names = append(names, name)
		if def.Hidden {
			hidden = append(hidden, name)
		}
	}
	return handlers, names, hidden, nil
}
