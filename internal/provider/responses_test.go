//go:build !nogateway

package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
)

// responsesSSE is a Responses stream with reasoning, text and a tool call.
const responsesSSE = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"gpt-x","output":[]}}

event: response.reasoning_summary_text.delta
data: {"type":"response.reasoning_summary_text.delta","sequence_number":1,"item_id":"rs_1","output_index":0,"summary_index":0,"delta":"think"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":2,"item_id":"msg_1","output_index":1,"content_index":0,"delta":"hello"}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":3,"output_index":2,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":""}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","sequence_number":4,"item_id":"fc_1","output_index":2,"delta":"{\"path\":\"a\"}"}

event: response.completed
data: {"type":"response.completed","sequence_number":5,"response":{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-x","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"ENC","summary":[{"type":"summary_text","text":"think"}]},{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello","annotations":[]}]},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{\"path\":\"a\"}","status":"completed"}],"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":3,"total_tokens":13}}}

`

func TestResponsesRoundTripsReasoningItems(t *testing.T) {
	var path, auth string
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		captured = nil
		_ = json.Unmarshal(body, &captured)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, responsesSSE)
	}))
	defer srv.Close()

	model := config.ResolvedModel{Key: "fixture/gpt-x:high", Provider: "fixture", Model: "gpt-x", MaxTokens: 4096, Thinking: "high"}
	p := fixtureProvider(t, "openai-responses", model, srv.URL+"/v1")
	tools := []agent.Tool{{Name: "read", Schema: `{"type":"object"}`}}
	events, err := runRequest(t, context.Background(), p, Request{APIKey: "fixture-key", Tools: tools})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if path != "/v1/responses" || auth != "Bearer fixture-key" || captured["model"] != "gpt-x" {
		t.Fatalf("upstream request: path %q, auth %q, model %v", path, auth, captured["model"])
	}
	if reasoning, _ := captured["reasoning"].(map[string]any); reasoning["effort"] != "high" || reasoning["summary"] != "detailed" {
		t.Fatalf("reasoning = %v", captured["reasoning"])
	}
	var got []string
	var items string
	var usage *agent.Usage
	for _, ev := range events {
		switch ev.Type {
		case "thinking", "text":
			got = append(got, ev.Type+":"+ev.Delta)
		case "tool_call":
			got = append(got, "tool_call:"+ev.ToolCall.ID+":"+ev.ToolCall.Arguments)
		case "reasoning":
			items = ev.Delta
		case "usage":
			usage = ev.Usage
		case "done", "error":
			got = append(got, ev.Type)
		}
	}
	if want := `thinking:think|text:hello|tool_call:call_1:{"path":"a"}|done`; strings.Join(got, "|") != want {
		t.Fatalf("events = %q, want %s", got, want)
	}
	if !strings.Contains(items, `"encrypted_content":"ENC"`) {
		t.Fatalf("reasoning items = %s", items)
	}
	if usage == nil || usage.InputTokens != 6 || usage.CacheReadTokens != 4 || usage.OutputTokens != 3 {
		t.Fatalf("usage = %+v", usage)
	}

	// The next turn sends the items back, and the tool result.
	messages := []agent.Message{
		{Role: agent.RoleUser, Content: []agent.ContentPart{{Type: "text", Text: "go"}}},
		{Role: agent.RoleAssistant, Content: []agent.ContentPart{
			{Type: "thinking", Text: "think", Reasoning: json.RawMessage(items)},
			{Type: "text", Text: "hello"},
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "call_1", Name: "read", Arguments: `{"path":"a"}`}},
		}},
		{Role: agent.RoleTool, Content: []agent.ContentPart{{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: "call_1", Content: "body"}}}},
	}
	if _, err := runRequest(t, context.Background(), p, Request{APIKey: "fixture-key", Tools: tools, Messages: messages}); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	input, _ := json.Marshal(captured["input"])
	for _, want := range []string{`"type":"reasoning"`, `"encrypted_content":"ENC"`, `"type":"function_call_output"`, `"call_id":"call_1"`} {
		if !strings.Contains(string(input), want) {
			t.Fatalf("input lacks %s: %s", want, input)
		}
	}
}
