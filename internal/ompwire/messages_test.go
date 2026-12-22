package ompwire

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"omp-lite/internal/agent"
)

func at(sec int) time.Time { return time.Unix(1700000000+int64(sec), 0).UTC() }

func decodeAll(t *testing.T, msgs []Message) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

func TestMessagesRoundTrip(t *testing.T) {
	meta := Meta{Key: "acme/plain", Provider: "acme", Model: "plain", API: "openai-completions"}
	records := []agent.TranscriptRecord{
		{Type: "header", Header: &agent.SessionHeader{ID: "s1"}},
		{Type: "message", Message: &agent.Message{Role: agent.RoleUser, Time: at(0),
			Content: []agent.ContentPart{{Type: "text", Text: "list files"}}}},
		{Type: "message", Message: &agent.Message{Role: agent.RoleAssistant, Time: at(1),
			Content: []agent.ContentPart{
				{Type: "thinking", Text: "hmm"},
				{Type: "text", Text: "checking"},
				{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":"ls"}`}},
			}}},
		{Type: "event", Event: &agent.StreamEvent{Type: "usage", Usage: &agent.Usage{InputTokens: 10, OutputTokens: 4, CacheReadTokens: 2, CacheWriteTokens: 1}}},
		{Type: "message", Message: &agent.Message{Role: agent.RoleTool, Time: at(2),
			Content: []agent.ContentPart{{Type: "tool_result", ToolResult: &agent.ToolResult{ToolCallID: "c1", Content: "a.txt", IsError: true}}}}},
		{Type: "message", Message: &agent.Message{Role: agent.RoleAssistant, Time: at(3),
			Content: []agent.ContentPart{{Type: "text", Text: "done"}}}},
	}
	got := decodeAll(t, Messages(records, meta))
	if len(got) != 4 {
		t.Fatalf("got %d messages, want 4: %v", len(got), got)
	}

	user := got[0]
	wantUser := map[string]any{
		"role":      "user",
		"content":   []any{map[string]any{"type": "text", "text": "list files"}},
		"timestamp": float64(at(0).UnixMilli()),
	}
	if !reflect.DeepEqual(user, wantUser) {
		t.Errorf("user = %v, want %v", user, wantUser)
	}

	asst := got[1]
	for key, want := range map[string]any{
		"role": "assistant", "api": "openai-completions", "provider": "acme", "model": "plain",
		"stopReason": "toolUse", "timestamp": float64(at(1).UnixMilli()),
	} {
		if asst[key] != want {
			t.Errorf("assistant %s = %v, want %v", key, asst[key], want)
		}
	}
	wantContent := []any{
		map[string]any{"type": "thinking", "thinking": "hmm"},
		map[string]any{"type": "text", "text": "checking"},
		map[string]any{"type": "toolCall", "id": "c1", "name": "bash", "arguments": map[string]any{"command": "ls"}},
	}
	if !reflect.DeepEqual(asst["content"], wantContent) {
		t.Errorf("assistant content = %v, want %v", asst["content"], wantContent)
	}
	wantUsage := map[string]any{
		"input": float64(10), "output": float64(4), "cacheRead": float64(2), "cacheWrite": float64(1), "totalTokens": float64(17),
		"cost": map[string]any{"input": float64(0), "output": float64(0), "cacheRead": float64(0), "cacheWrite": float64(0), "total": float64(0)},
	}
	if !reflect.DeepEqual(asst["usage"], wantUsage) {
		t.Errorf("usage = %v, want %v", asst["usage"], wantUsage)
	}

	result := got[2]
	wantResult := map[string]any{
		"role": "toolResult", "toolCallId": "c1", "toolName": "bash", "isError": true,
		"content":   []any{map[string]any{"type": "text", "text": "a.txt"}},
		"timestamp": float64(at(2).UnixMilli()),
	}
	if !reflect.DeepEqual(result, wantResult) {
		t.Errorf("toolResult = %v, want %v", result, wantResult)
	}

	last := got[3]
	if last["stopReason"] != "stop" {
		t.Errorf("last stopReason = %v, want stop", last["stopReason"])
	}
	if usage, _ := last["usage"].(map[string]any); usage["totalTokens"] != float64(0) {
		t.Errorf("assistant without a usage event should carry zero usage, got %v", last["usage"])
	}
}

func TestMessagesKeepsTheCompactionSummary(t *testing.T) {
	records := []agent.TranscriptRecord{{Type: "message", Message: &agent.Message{Role: agent.RoleSystem, Time: at(3),
		Content: []agent.ContentPart{{Type: "text", Text: "Compaction summary\n\nearlier work"}}}}}
	got := decodeAll(t, Messages(records, Meta{}))
	if len(got) != 1 || got[0]["role"] != "compactionSummary" || got[0]["summary"] != "earlier work" || got[0]["tokensBefore"] != float64(0) {
		t.Fatalf("messages = %v", got)
	}
}

func TestMessagesKeepsTheThinkingSignature(t *testing.T) {
	records := []agent.TranscriptRecord{{Type: "message", Message: &agent.Message{Role: agent.RoleAssistant, Time: at(0),
		Content: []agent.ContentPart{{Type: "thinking", Text: "hm", Signature: "sig-1"}}}}}
	got := decodeAll(t, Messages(records, Meta{}))
	block := got[0]["content"].([]any)[0].(map[string]any)
	if block["thinkingSignature"] != "sig-1" {
		t.Fatalf("block = %v", block)
	}
}

func TestMessagesBadToolArgumentsBecomeEmptyObject(t *testing.T) {
	records := []agent.TranscriptRecord{{Type: "message", Message: &agent.Message{Role: agent.RoleAssistant, Time: at(0),
		Content: []agent.ContentPart{{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "bash", Arguments: `{"command":`}}}}}}
	got := decodeAll(t, Messages(records, Meta{}))
	call := got[0]["content"].([]any)[0].(map[string]any)
	if !reflect.DeepEqual(call["arguments"], map[string]any{}) {
		t.Fatalf("arguments = %v, want {}", call["arguments"])
	}
}
